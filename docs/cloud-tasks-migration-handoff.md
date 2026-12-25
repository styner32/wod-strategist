# Redis Asynq → Cloud Tasks / Cloud Run Jobs 인수인계

2026-12-22 KST · `sunjin/cloud-tasks` · Phase 3B dev 검증 완료, 3C·3D 배포 전

## 다음 스레드에서 먼저 할 일

1. 아래 요청을 새 스레드에 붙여 넣는다. 배포와 유료 리플레이는 사용자가 실행한다.
2. 같은 체크아웃에서 `git status --short --branch`, `git log -5 --oneline`, `git diff --stat`으로 작업 트리와 배포할 이미지의 차이를 확인한다.
3. 기존 12종에서 3C 13종, 3D 14종 순서로 활성화한다. 단계별로 새 세션을 검증한다.
4. 3D 검증 후에는 [Redis 제거 계획](#phase-3d-이후-redis-제거-계획)을 따른다. 미이관 5종의 신규 요청 중지는 다음 작업으로 남아 있다.

> wod-strategist의 docs/cloud-tasks-migration-handoff.md, AGENTS.md, api/AGENTS.md를 읽고 현재 브랜치와 미커밋 변경부터 확인해 주세요. Phase 3C·3D 배포 결과는 세션 <SESSION_ID>의 report.json, DB, HTTP 워커·워커 풀 및 Job 로그로 검증하세요. 실패가 있으면 우선 수정하세요. 실제 배포와 유료 make test-live는 제가 합니다.

## 진행 상태와 판단 기준

목표는 긴 작업으로 인해 다른 세션이 대기하는 현상을 줄이고, 가능한 작업을 30분 이내로 분할해 독립적으로 확장하는 것이다. 큰 파일을 로컬에서 한 번에 처리하는 단계는 Cloud Run Job을 쓴다. 상시 워커와 Memorystore가 남아 있는 동안 기본 비용은 계속 발생한다.

| 구간 | 현재 경로와 근거 | 확인할 항목 |
| --- | --- | --- |
| 기존 6종 | `activity:review`, `sensor:telemetry`, `analysis:summary`, `analysis:enrichment`, `hardsub:generate`, `media:prepare_chunk` | 로컬 dev 설정에서 활성. 센서·Activity Review의 실제 경로는 HTTP 로그로 확인 |
| 병합 | `media:merge` → Cloud Run Job, 실행 슬롯 2개 | `media:coordinate` 활성화 시 HTTP 워커가 새 Job을 기동한다. 기존 Redis 소유 작업과 복구는 워커 풀에서 처리한다. |
| Phase 2A~2D | 단계 분리 `81caf09`, `video:pass2_poll` 3분 `14150dd`, `video:finalize` 15분 `8db324c`, 녹화 v1 `video:analysis` 초기 분석·추가 제출 20분 `079fe57` | 로컬 dev 설정에서 활성. 초기 분석, 폴링, 최종화는 각각 실행 백엔드를 확인 |
| Phase 2E | `video:pass2_segment` 개별 구간 10분, 마이그레이션 77, `recording_pass2_cloud_segments.go` | 개별 구간 실행 시 백엔드 확인 |
| Phase 3A·3B | 녹화 v1 `chunk:analysis-with-session` 청크당 10분, `media:coordinate` 1분, 마이그레이션 78~80 | 12종 dev 리플레이 통과 |
| Phase 3C | `media:prepare_analysis`, 마이그레이션 81 | 병합 결과 1000 MiB 이하는 Cloud Tasks, 초과는 별도 Cloud Run Job |
| Phase 3D | `injury:analysis`, 마이그레이션 82 | 부상 입력이 있는 세션에서 WOD 완료 후 별도 결과 확인 |

코드는 14개 작업 유형을 지원한다. dev에서 활성화된 유형은 실행 중인 리비전의 설정으로 확인한다. `media:merge`와 `media:prepare_analysis`(1000 MiB 초과 시)는 별도 Cloud Run Job 설정을 쓴다.

3A의 핵심 변경은 `api/internal/db/migrations/000078_recording_chunk_ai_cloud.*.sql`, `api/internal/worker/recording_chunk_analysis.go`, `recording_media.go`, `api/internal/controllers/recording_media_handlers.go`, `session_analysis_handlers.go`, `web/src/history/SessionDetailPage.tsx`에 있다. 청크 접수 시 `recording_chunks.ai_use_cloud_tasks`로 소유자를 고정한다. `ai_dispatched`는 발행 예약, `ai_execution_backend`는 실제 선점, `ai_check_at`은 다음 조회 또는 실행 만료 시각이다. `ai_dispatch_version`은 1부터 시작한다. 발행 후 설정을 바꿔도 기존 청크의 소유자는 유지된다.

### 직전 dev 리플레이 기록

근거는 로컬 `api/tmp/live-replay/runs/<SESSION_ID>/report.json`이다. 파일은 다른 체크아웃에서 보이지 않을 수 있다.

| 세션 | 기록 |
| --- | --- |
| `WOD-20261222-01MADAWQQHZQSVEG9C3FFF407S` | passed. 원본 30개 준비 Cloud Tasks, 병합 Job |
| `WOD-20261222-01MADCA5GW9NHRVQMXQF5SPWTR` | passed. 위 조건과 Pass 2 폴링 Cloud Tasks |
| `WOD-20261222-01MADDT2D7GD2K8CWAH8B0KPMP` | failed. 폴링 Cloud Tasks, 최종화 Redis. 백엔드 기대값 불일치 |
| `WOD-20261222-01MADW5FWM19JXV1WR14Z9FBWZ` | 로컬 파일의 최종 저장 상태는 running. 초기 분석·폴링·최종화가 모두 cloud_tasks, 준비 30/30, 병합 Job. 전체 성공 판정은 별도 확인 필요 |
| `WOD-20261222-01MAE43KAV1KKT42EC5C5447JJ` | failed. dev DB `ai_attempts`/`ai_next_attempt_at` 누락(`000078` 기적용 후 제자리 수정). `000080_recording_chunk_ai_retry_columns` 추가로 해결 |
| `WOD-20261222-01MAE77FP7X6DKFZ5RQC3PCTSQ` | failed. 12종 Terraform 적용(16:17~16:18 KST) 이전 실행으로 청크 AI가 Redis로 발행됨 |
| `WOD-20261222-01MAEA5FWST11WXMQCSX3YCFAB` | passed (`7699319`, 16:24~16:37 KST). 12종 Cloud Tasks + 병합 Job(`worker_http` 기동) + 청크 AI 30/30 `cloud_tasks` 재시도 0회. `media:prepare_analysis`만 워커 풀(`23ms`) 실행 확인 → Phase 3C 착수 근거 |
| `WOD-20261222-01MAEEV8B65T459N9B5R528PJZ` | passed (`c006459`, 17:45~18:00 KST). 14종 Cloud Tasks + 병합 Job(`media:prepare_analysis`·`injury:analysis` 실검증 완료), 상시 워커 풀 실행 0건, HTTP 500·`db_busy`·재시도 0건 |

## 3C·3D dev 배포 순서

저장소 루트에서 실행한다. 세 프로세스가 새 유형을 인식하기 전까지 기존 활성 목록을 유지한다. 구 바이너리가 지원하지 않는 유형을 받으면 설정 검증에서 종료되며 Cloud Run에는 PORT=8080 오류로 표시될 수 있다.

### 1. 마이그레이션을 먼저 적용

`api/Makefile`의 `GIT_SHA` 기본값은 HEAD다. 미커밋 변경을 구분할 수 있도록 이번 빌드에 고유 태그를 붙인다. `update-image-migrate`는 이미지를 push하고 `migrate-up-remote`는 현재 Job을 비동기로 실행한다. 아래는 실행 이미지와 완료 여부를 명시하는 방법이다.

```bash
release_tag="dev-phase3cd-$(date +%Y%m%d-%H%M%S)"
make -C api GIT_SHA="$release_tag" update-image-migrate
gcloud run jobs update wod-strategist-migrate-dev \
  --image="asia-northeast3-docker.pkg.dev/gen-lang-client-0826771503/wod-strategist-repo-dev/migrate:$release_tag" \
  --region=asia-northeast3 --project=gen-lang-client-0826771503
gcloud run jobs execute wod-strategist-migrate-dev --wait \
  --region=asia-northeast3 --project=gen-lang-client-0826771503
```

현재 빌드는 새 유형을 켜기 전에도 81의 분석 준비 컬럼과 82의 부상 분석 컬럼을 참조한다. dev DB가 `82 / false`이고 아래 컬럼이 모두 있는지 확인한 뒤 이미지를 배포한다. 이후 마이그레이션이 추가되면 해당 버전까지 적용을 확인한다.

```sql
SELECT version, dirty FROM schema_migrations;
SELECT table_name, column_name FROM information_schema.columns
WHERE table_schema = 'public' AND (
  (table_name = 'recording_media_runs' AND column_name IN
      ('pass2_segment_execution_backend','coordinate_use_cloud_tasks','coordinate_execution_backend',
       'coordinate_seq','coordinate_dirty','coordinate_lease_token','coordinate_check_at'))
  OR (table_name = 'recording_chunks' AND column_name IN
      ('ai_use_cloud_tasks','ai_execution_backend','ai_dispatch_version','ai_attempts','ai_check_at','ai_next_attempt_at'))
  OR (table_name = 'analysis_video_preparations' AND column_name IN
      ('backend','execution_backend','cloud_task_check_at'))
  OR (table_name = 'analysis_results' AND column_name = 'injury_processing')
) ORDER BY 1, 2;
```

### 2. 이미지와 큐를 먼저 준비

같은 셸에서 계속한다. 아래 예시는 기존 12종과 병합 Job이 활성화된 dev 기준이다. `enabled_before`를 실제 리비전과 대조한다. 첫 적용에서 기존 목록과 `prepare_analysis_job_enabled=false`를 명시해 로컬 설정에 새 유형이 있어도 신규 발행을 보류한다.

```bash
make -C api GIT_SHA="$release_tag" update-image-worker update-image-api
make -C api deploy-worker-http deploy-worker deploy-api
terraform -chdir=infra validate
enabled_before='activity:review,sensor:telemetry,analysis:summary,analysis:enrichment,hardsub:generate,media:prepare_chunk,video:pass2_poll,video:finalize,video:analysis,video:pass2_segment,chunk:analysis-with-session,media:coordinate'
terraform -chdir=infra apply -var="cloud_tasks_enabled_types=$enabled_before" \
  -var="merge_job_image_tag=$release_tag" -var='prepare_analysis_job_enabled=false'
```

- `merge_job_image_tag`를 지정하면 준비 Job을 비활성화한 상태에서도 두 Job이 생성된다. 두 이미지가 방금 게시한 `worker:$release_tag`인지 확인한다. 구 태그는 `WORKER_MODE=prepare_analysis_job`을 지원하지 않을 수 있다.
- 세 deploy 대상은 `:latest`를 사용한다. Artifact Registry의 이번 빌드 digest와 실행 리비전 digest를 대조한다. API와 HTTP는 최신 Ready 리비전에 트래픽 100%, 풀은 최신 리비전에 인스턴스 할당 및 구 리비전 종료를 확인한다. 구 워커는 Cloud 전용 청크를 Redis에 발행할 수 있다.
- 신규 큐 `media-prepare-analysis`, `injury-analysis`의 조회 권한과 OIDC 호출 계정의 HTTP 서비스 `roles/run.invoker`를 확인한다. 세 프로세스의 `CLOUD_TASKS_PREPARE_ANALYSIS_QUEUE_PATH`, `CLOUD_TASKS_INJURY_ANALYSIS_QUEUE_PATH`와 시작 로그 `Cloud Tasks routing configured`를 확인한다.
- HTTP 워커와 워커 풀에 `MERGE_JOB_NAME`, `MERGE_JOB_ENABLED=true`, `PREPARE_ANALYSIS_JOB_NAME`, `PREPARE_ANALYSIS_JOB_ENABLED=false`가 필요하다. 두 Job에 대해 워커 계정의 `run.jobs.run`과 `run.jobs.runWithOverrides` 권한도 확인한다.
- API와 워커 풀에서 `CLOUD_TASKS_TARGET_URL`이 HTTP 서비스의 `/tasks`를 가리켜야 한다. HTTP 워커는 들어온 요청에서 후속 발행 URL을 구성한다.
- 웹의 **청크 분석 재시도**와 **부상 분석 재시도** 버튼을 배포할 때는 별도로 `make -C api deploy-web`을 사용한다. 이 명령은 `gs://formbuddy.fit`에 동기화하고 Cloudflare Worker도 배포한다. CLI 리플레이는 API에 직접 연결한다.

### 3. Phase 3C 활성화 및 검증 (13종)

구 리비전이 종료되면 `media:prepare_analysis`와 대용량 준비 Job을 켠다. 아래 예시는 개별 구간 검증을 위해 영상 배치를 끈다. 같은 dev의 다른 세션에도 적용되므로 기존 배치 설정을 기록하고 진행 중인 녹화가 없는 시간에 적용한다.

```bash
enabled_3c="$enabled_before,media:prepare_analysis"
terraform -chdir=infra apply -var="cloud_tasks_enabled_types=$enabled_3c" \
  -var="merge_job_image_tag=$release_tag" -var='prepare_analysis_job_enabled=true' \
  -var='gemini_batch_enabled_tasks=activity:review'
```

세 프로세스의 새 설정과 두 워커의 `PREPARE_ANALYSIS_JOB_ENABLED=true`를 확인한다. 아래 유료 명령은 사용자가 실행한다. `LIVE_TEST_*_BACKEND`는 실행 경로를 검사하며, 라우팅은 배포한 서버 설정이 결정한다.

```bash
LIVE_TEST_PREPARE_ANALYSIS_BACKEND=cloud_tasks \
LIVE_TEST_CHUNK_ANALYSIS_BACKEND=cloud_tasks \
LIVE_TEST_COORDINATE_BACKEND=cloud_tasks \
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

Grace는 1000 MiB 이하 경로를 검증한다. 대용량 Job은 병합 영상이 1000 MiB를 초과하는 별도 픽스처로 `LIVE_TEST_PREPARE_ANALYSIS_BACKEND=cloud_run_jobs`를 지정한다. 준비 Job 로그의 `run_id`와 `preparation_id`를 DB와 대조한다.

### 4. Phase 3D 활성화 및 검증 (14종)

3C 통과 후 `injury:analysis`를 추가한다. 세 프로세스 교체 후 부상 입력과 기대 백엔드를 함께 지정해 새 세션으로 검증한다.

```bash
enabled_3d="$enabled_3c,injury:analysis"
terraform -chdir=infra apply -var="cloud_tasks_enabled_types=$enabled_3d" \
  -var="merge_job_image_tag=$release_tag" -var='prepare_analysis_job_enabled=true' \
  -var='gemini_batch_enabled_tasks=activity:review'
```

```bash
LIVE_TEST_INJURIES=Knee \
LIVE_TEST_INJURY_BACKEND=cloud_tasks \
LIVE_TEST_PREPARE_ANALYSIS_BACKEND=cloud_tasks \
make test-live WOD=grace
```

`-var`는 이번 명령에만 적용된다. 다음 적용 전에 `infra/terraform.tfvars`의 `cloud_tasks_enabled_types`, `merge_job_image_tag`, `prepare_analysis_job_enabled`에 마지막으로 검증한 값을 저장한다. 배치 설정을 바꿨다면 기존 `gemini_batch_enabled_tasks`로 복원하고 적용한다. 배치 검증은 위 3C 명령에서 `LIVE_TEST_PASS2_SEGMENT_BACKEND`를 `LIVE_TEST_PASS2_POLL_BACKEND=cloud_tasks`로 바꾼다. 즉시 완료되면 폴링 실행 증거가 없어 엄격 검증에 실패할 수 있다.

### 5. 세션 판정과 장애 복구

- 3C는 `chunk_preparation.analysis_preparation_execution_backend`가 파일 크기에 따라 `cloud_tasks` 또는 `cloud_run_jobs`인지 확인한다. 완료 후 준비 행은 `READY`, 부모의 `merge_job_slot`은 0이어야 한다.
- 3D는 `injury.status=completed`, `injury.available=true`, `injury.execution_backend=cloud_tasks`와 `injury.run_id`를 확인한다. 부상 분석이 실패해도 WOD는 완료 상태를 유지한다.
- 보고서의 `status=passed`, 세션·프로필·API 빌드, `chunk_preparation`을 확인한다. 3A는 `ai_cloud_tasks = 업로드 영수증 수`, `ai_redis = 0`이고 모든 원본의 분석 결과가 완료되어야 한다. `native_ready`는 원본 수, `cloud_tasks_ready = total`은 병합용 변환까지 합한 수다. 예전 Grace 기록의 30은 참고값이다.
- `coordinate_execution_backend=cloud_tasks`, `merge_execution_backend=cloud_run_jobs`, `video_analysis_execution_backend=cloud_tasks`, 개별 실행 시 `pass2_segment_execution_backend=cloud_tasks`, `finalize_execution_backend=cloud_tasks`를 확인한다. 요약과 Agentic 항목, 정리 상태, 하드섭은 각각의 보고서 항목을 확인한다.
- 세션의 시작~종료 시각으로 Cloud Logging을 제한한다. `wod-strategist-worker-http-dev`와 `wod-strategist-worker-dev`에서 `session_id`로 찾은 뒤 `task_type`, `task_id`, 실행 시간으로 연결한다. `Cloud Tasks dispatch completed`의 `status=db_busy`, `retry_count`, 401/403, deadline, 모델 fallback, API·워커의 pool wait를 확인한다. 센서와 Activity Review는 HTTP 로그로 검증한다. HTTP 200에는 중복 무시와 기록된 실패도 포함된다.
- 아래 SQL의 세션 ID와 프로필을 실제 값으로 바꾼다. 토큰 사용은 요청 키, 모델 및 로그와 함께 확인한다. 프레임 그리드, 분할 호출, 코칭 등은 별도 기록될 수 있다.

```sql
SELECT r.id, r.state, r.failed_stage, r.dispatch_version, r.merge_execution_backend,
       r.coordinate_use_cloud_tasks, r.coordinate_execution_backend, r.coordinate_seq,
       r.coordinate_dirty, r.coordinate_check_at, r.video_analysis_execution_backend, r.pass2_poll_execution_backend,
       r.pass2_segment_execution_backend, r.finalize_execution_backend
FROM recording_media_runs r WHERE r.profile_id = 10 AND r.session_id = '<SESSION_ID>';

SELECT r.id, r.merged_bytes, r.merge_job_slot, p.id AS preparation_id, p.state,
       p.backend, p.execution_backend, p.cloud_task_check_at
FROM recording_media_runs r JOIN analysis_video_preparations p ON p.run_id = r.id
WHERE r.profile_id = 10 AND r.session_id = '<SESSION_ID>';

SELECT status, injury_processing->>'status' AS injury_status,
       injury_processing->>'run_id' AS run_id,
       injury_processing->>'execution_backend' AS execution_backend
FROM analysis_results
WHERE profile_id = 10 AND session_id = '<SESSION_ID>' AND analysis_type = 'wod';

SELECT c.capture_order, c.ai_use_cloud_tasks, c.ai_dispatched, c.ai_execution_backend,
       c.ai_dispatch_version, c.ai_attempts, c.ai_check_at, c.ai_next_attempt_at,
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
| 청크 AI·분석 영상 준비·부상 분석의 Cloud Tasks 생성 응답 유실 | 선점 전 2분 뒤 같은 이름으로 GetTask. 존재하거나 일시적 조회 오류면 2분 연기. 400·401·403·404 또는 큐 설정 누락은 실패 기록 |
| 청크 선점 후 일시 오류 | 모델 호출 전 일시적 조회 실패, HTTP 429·5xx(501 제외), 연결 거부, 빈 응답, 잘못된 JSON은 최대 3회 시도한다. 기본 지연은 15초·30초이며 더 긴 `Retry-After`는 최대 5분까지 적용한다. 명시적 차단 및 유료 호출 결과가 불확실한 EOF·타임아웃은 자동 재호출을 중단한다. 저장 오류는 DB 작업만 재시도한다. |
| 일부 청크 실패 | 녹화·병합·입력 준비까지 완료 후 `failed_stage=chunk_analysis`. 웹의 **청크 분석 재시도** → `POST /api/v1/retry-analysis`. 실패한 Cloud 청크만 버전 증가. 기존 성공·병합·분석 입력 재사용 |
| 2E 일부 구간 실패 | 신규 선점 중단, 실행 중인 형제 구간 종료·정리 확인 후 수동 영상 분석 재시도. 완료된 체크포인트 재사용 확인 |
| 분석 입력 준비 실패 | `failed_stage=analysis_preparation` 확인 후 `POST /api/v1/retry-analysis`. 예약된 백엔드와 검증된 산출물을 유지한다. |
| 부상 분석 실패 | 웹 세션 요약에서 **부상 분석 재시도**를 누르면 `POST /api/v1/sessions/:session_id/injury-analysis/resume`에 `{"profile_id":10,"expected_run_id":"<실패한 실행 ID>"}`를 보낸다. 진행 중이면 현재 실행 ID를 반환한다. 더 최근 실행이 끝났으면 `409 INJURY_ANALYSIS_STALE`로 최신 상태를 다시 읽는다. 보관·자동 처리 취소 세션과 입력이 없는 이전 기록은 저장된 결과만 표시한다. |
| 긴급 롤백 | 활성 목록을 이전 값으로 되돌린다. 기존 12종으로 복원하면 `prepare_analysis_job_enabled=false`도 지정한다. 이미 예약된 작업을 소진할 때까지 새 Job 이미지 태그, 리시버, 큐, IAM, 스키마를 유지한다. |

부상 분석의 Cloud Tasks 전달은 DB 선점 전 재시도가 가능하다. 선점 후 분석 실패는 수동 재개 대상으로 기록한다. Redis 부상 분석은 최초 실행을 포함해 최대 3회 시도한다. 같은 원본과 입력의 완료 결과를 다시 저장해도 같은 분석을 자동으로 재실행하지 않는다. Gemini 파일이 만료되어 재업로드할 때는 저장된 GCS 세대 번호가 있으면 해당 세대를 사용한다.

## Phase 3D 이후 Redis 제거 계획

**2026-12-23** — 현재 이관 범위는 `injury:analysis`까지다. Zero Redis 모드에서는 미이관 5종과 직접 업로드의 신규 실행을 중지한다. 기존 큐 소진 대기는 생략하며 지원 기능은 기록 화면에서 수동으로 재개한다.

### 1. 3C·3D 배포 확인

- `WOD-20261222-01MAEEV8B65T459N9B5R528PJZ` (`c006459`, `schema_migrations=82/false`)로 14종 Cloud Tasks + 병합 Job 및 `media:prepare_analysis`·`injury:analysis` 검증 완료. (상시 워커 풀 실행 0건)

### 2. Step 1: 복구 루프 5종 분리 (`worker_http` + Cloud Scheduler) — 배포·검증 완료

- `RunRecoverySweep`은 센서·녹화 미디어·Enrichment·하드섭·부상 분석·미이관 Redis 실행 정리를 순차 처리한다. 전체 45초에서 남은 시간을 남은 도메인 수로 나눈다. 녹화 미디어·Enrichment·하드섭·부상 분석은 ID 순으로 50건씩 조회한다.
- Redis fallback을 끈 경우에만 기존 Redis 실행을 종료한다. 센서·하드섭·부상 분석·요약·추가 분석은 `REDIS_QUEUE_DISABLED`를 저장한다. 이전에 성공한 결과와 원본 입력은 재사용한다. 추가 분석의 소유 업로드는 Cloud Tasks로 정리하며, 요약과 추가 분석의 새 작업은 각각 발행 직전에 예약한다.
- 촬영 중인 v1 세션은 문제가 된 입력만 실패 처리하고 나머지 영수증을 계속 받는다. 접수 완료 후 Redis 작업으로 막힌 녹화는 `FAILED`와 `failed_stage=redis`를 기록한다. 기존 Cloud 영상 준비와 병합 Job은 완료까지 유지한다. 웹에서 재시도하면 `POST /retry-analysis`가 미완료 입력과 조정 작업을 Cloud로 옮긴다. Pass 2 배치가 정리되기 전에는 재개 요청을 거절한다. 같은 병합 요청을 반복해도 유료 작업을 시작하지 않는다.
- 미이관 청크 재분석·세션 재분석·인식 리뷰에서 `QUEUED`와 `RUNNING` 실행은 실패 처리해 기록 보관을 허용한다. 해당 기능은 재구현 후에 재개할 수 있다. 활동 리뷰는 이전 큐를 식별할 필드가 없어 기존 시간 제한, 실행 잠금과 Cloud Tasks 조회로 수동 재개 가능 여부를 판정한다.

- `POST /internal/recover`는 동일 인스턴스에서 실행이 겹치면 `200 already_running`, 2초 내 DB 연결을 확보하지 못하면 `503 db_busy`와 `Retry-After: 30`을 반환한다. 복구 중 오류나 시간 초과가 발생하면 `500` 응답의 `failed_domains`와 로그를 확인한다. 미처리 작업은 다음 분에 다시 검사한다.
- `infra/apis.tf`, `infra/scheduler.tf`: `cloudscheduler.googleapis.com` 및 `worker_recovery` (1분 주기, `attempt_deadline=60s`, `retry_count=0`, `run_sa` OIDC). dev에서 `200 ok` 확인 완료.

### 3. Step 2: `api`·`worker_http` Zero-Redis 전환, 웹 직접 업로드 중지, 미이관 5종 차단 — 코드 구현 완료

- **설정 및 기동**: `REDIS_URL`은 `api`와 `WORKER_MODE=http`에서 14종 Cloud Tasks 전체(및 `worker_http`는 `MERGE_JOB_ENABLED=true`, `PREPARE_ANALYSIS_JOB_ENABLED=true`)가 켜져 있으면 생략할 수 있다. `WORKER_MODE=asynq` 워커 풀은 계속 `REDIS_URL`을 필수로 요구한다. Redis 미설정 시 `api`·`worker_http`는 untyped `nil` fallback으로 `RoutingQueueClient`를 생성하며, fallback 호출은 `ErrRedisQueueDisabled`를 반환한다.
- **미이관 5종 + 직접 업로드 차단**: Redis fallback이 없을 때 아래 9개 `POST`는 인증·소유권·보관/취소 확인 뒤 DB 행 생성·GCS 호출·큐 발행 전에 `409 Conflict` (`error_code: "FEATURE_PAUSED"`)를 반환한다. 조회 `GET` API, `POST /upload-url`, recording v1 `POST /retry-analysis`, `POST /chunk-complete`, `POST /merge-chunks`는 그대로 유지한다.
  - 직접 업로드: `/upload`, `/upload-complete`, 구형(비 v1) `/retry-analysis`
  - 수동 5종: `/sessions/:session_id/chunks/:chunk_id/reanalyses`, `/sessions/:session_id/chunks/batch-reanalyses`, `/sessions/:session_id/reanalyses`, `/sessions/:session_id/recognition-reviews`, `/verify-highlights`, `/generate-highlight`
- **웹 UI**: 데스크톱·모바일 내비게이션과 빈 기록 화면의 `/upload` 링크를 제거하고, `/upload` 라우트는 Polar H10 모바일 앱 촬영 안내 카드로 교체했다. 스트레칭 미디어가 쓰는 `web/src/api/upload.ts`(`uploadToGCS`)는 유지한다.
- 모바일과 웹은 인증된 `GET /api/v1/processing-capabilities`로 생성 가능 여부를 확인한다. 모바일 직접 업로드는 세션 생성과 GCS 전송 전에 차단한다. 웹 재분석 일괄 요청은 `FEATURE_PAUSED` 응답에서 중단한다.

#### dev 배포 순서

1. 검증한 커밋에서 `make -C api update-image-api update-image-worker`로 이미지를 게시한다. `infra/terraform.tfvars`의 `merge_job_image_tag`를 실제로 게시한 worker 태그로 지정한다. 두 영상 Job은 이 태그를 공유한다. `2b4c367`은 `prepare_analysis_job` 모드 도입 이전 커밋이다.
2. Redis를 사용하는 기존 환경에서 `make -C api deploy-worker deploy-worker-http deploy-api`로 서버를 먼저 배포한다. 웹은 `make -C api deploy-web`으로 배포하고 모바일 앱을 갱신한다.
3. 모든 14개 타입과 두 Job을 활성화하고 `enable_redis_fallback = false`로 `terraform -chdir=infra plan`을 확인한다. `terraform -chdir=infra apply`를 실행하면 API·HTTP 워커에서 Redis 주소가 빠지고 기존 워커 풀은 0개로 축소된다. 신규 촬영 전에 풀의 실행 인스턴스 수와 두 Job의 이미지 태그를 확인한다.
4. `api`와 `worker_http`의 `without Redis (Cloud Tasks only)` 로그, `POST /internal/recover` 결과와 기존 실행의 DB 실패 상태를 확인한다. 조회 권한 오류와 배치 정리 오류는 `failed_domains`에 기록된다. 실패 건을 수동 재개한 후 성공한 청크의 실행 버전과 비용이 유지되는지 확인한다.
5. 사용자가 직접 `make test-live`를 실행한 뒤 `token_usages`와 Cloud Logging을 확인한다. 검증이 끝나면 다음 단계에서 워커 풀과 Memorystore를 제거한다.

### 미이관 5종의 재구현 기준

| 기능 | 차단할 POST 경로 (`/api/v1` 하위)와 호출부 | Redis 제거 후 재구현 기준 |
| --- | --- | --- |
| `chunk:debug-reanalysis` | `/sessions/:session_id/chunks/:chunk_id/reanalyses`, `/sessions/:session_id/chunks/batch-reanalyses` · 웹 `SessionDetailPage` | 청크별 선점과 중복 요청 방지. 일괄 요청 실패 시 단건 우회 호출을 막고 실패분만 재개 |
| `session:debug-reanalysis` | `/sessions/:session_id/reanalyses` · `SessionReanalysisPanel`, `WODTrainingPanel` | `completed_segments` 재사용, 30분 이내 구간 단위 병렬 실행과 최종 합산 1회 |
| `recognition:review` | `/sessions/:session_id/recognition-reviews` · `RecognitionReviewPanel` | 실행 전체 advisory lock을 짧은 DB 선점으로 전환. 모델 호출 전에 연결을 반납하고 snapshot 버전 대조 |
| `highlight:verify` | `/verify-highlights` · `VerifyHighlights` | 후보 묶음별 결과 저장, 이전 버전 응답 무시, 부분 재개 |
| `highlight:generate` | `/generate-highlight` · 모바일 `useHighlightResults` | 입력 세대별 결과 중복 생성 방지. 다운로드·편집·업로드 실측 후 장시간 작업은 Job으로 처리 |

정상 녹화의 `chunk:analysis-with-session`, 실패한 v1 분석의 `/retry-analysis`, `activity:review`, `analysis:enrichment`의 Agentic 하이라이트, 하드섭과 부상 분석은 계속 지원한다. 차단 테스트에서 위 5종의 새 실행 행·큐 메시지·모델 호출이 모두 0건인지 확인한다.

### 3. 단일 영상 업로드와 이전 기록 처리

| 진입점 | 현재 의존성 | 제거 전 완료 조건 |
| --- | --- | --- |
| 촬영 `/chunk-complete` → `/merge-chunks` | `app/workout/record.tsx`가 v1 영수증과 manifest 전달 | 촬영 중 청크 병렬 처리, 병합, 준비, 최종화, 재시도까지 신규 Redis 발행 0건 |
| 모바일 파일 업로드·오프라인 재개·웹 업로드 | `features/wod/api.ts`의 `processWorkoutVideo`, `store/useVideoQueue.ts`, `web/src/upload/UploadPage.tsx` → `/upload-complete` | 녹화와 별도로 단일 원본을 접수해 GCS generation, 운동·부상 입력과 첫 작업 예약을 같은 트랜잭션에 저장 |
| 직접 `/upload`와 구형 `/retry-analysis` | `video_processing_handlers.go` → `enqueueSessionAutomaticTaskWithMetadata` → `LEGACY` 및 Redis `video:analysis` | 기존 ID·원본 선택·운동 정보를 보존하고 수동 요청으로만 새 실행을 예약. 원본이 없는 경우 명시적 오류 반환 |

`RoutingQueueClient.Enqueue`는 기존 `video:analysis`를 Redis로 보낸다. HTTP 수신기는 준비 행과 실행 ID가 필요하다. `recordingManifest`는 빈 목록을 거부하고 `chunkPreparationStatus`는 청크 준비 행을 조인한다. 단일 영상은 유효한 입력 상태와 웹 재개 판정을 함께 설계해야 한다. 긴 단일 영상의 `splitAndAnalyzeChunks`와 `analyzeChunkInline`은 분할 Job과 독립 청크 처리로 나누고 이후 단계는 기존 준비·Pass 2·최종화 경로를 재사용한다.

### 4. 워커 풀에서 복구 분리

`api/cmd/worker/main.go`의 `runAsynqWorker`가 센서 10초, 녹화 15초, enrichment·하드섭·부상 분석 각 30초 복구를 시작한다. 14종 활성화 후에도 이 루프가 미발행 작업, Job 종료 후 다음 단계, 만료된 실행과 정리를 담당한다.

1. 복구를 종류별로 실행 시간과 조회량에 제한이 있는 단일 실행 함수로 분리한다. 평상시에는 완료 이벤트가 다음 작업을 호출하고, 유실된 이벤트는 독립 예약 실행으로 복구한다. 주기 변경에 따른 지연을 측정한다.
2. 기존 풀과 새 실행 주체가 겹치는 동안 동일 실행 ID·버전·lease·확인 시각을 조건으로 갱신한다. DB 잠금을 해제한 뒤 Cloud Tasks와 GCS를 호출한다. 예약 전 연결 부족은 `503 + Retry-After`로 전달을 재시도한다. 선점한 유료 작업의 결과가 불확실하면 수동 복구로 넘긴다.
3. 풀의 복구 루프를 종류별로 중지한 뒤 HTTP 워커가 0개에서 시작하는 상황을 검증한다. 작업 생성 응답 유실, 조회 권한 오류, 실행 만료, 두 Job 슬롯 포화, 배치 정리, 보관·취소 경합을 재현한다. 같은 실행의 중복 과금이나 미완료 행 누락이 없어야 한다.

### 5. Redis 의존성 확인 및 제거

현재 dev에는 사용자가 없어 Redis 큐 소진 대기는 생략한다. 전환 기준은 새 녹화·업로드·복구·수동 재개에서 Redis 발행이 0건이고, 기존 테스트 기록이 복구 루프에서 Redis 작업을 다시 만들지 않는 것이다.

| 확인 위치 | 종료 전에 확인할 내용 |
| --- | --- |
| Redis DB 5 | `default`, `sensor`, `media:chunk`, `media:session`, `video:pass2`, `video:stages`의 신규 발행과 자동 재발행 경로 확인 |
| 녹화·병합·준비 | `coordinate_use_cloud_tasks`, `merge_backend`, `ai_use_cloud_tasks`, `chunk_media_preparations.use_cloud_tasks`, `analysis_video_preparations.backend`를 기준으로 미완료·재시도 가능 행 확인. 기존 빈 backend는 Redis 소유 |
| Pass 2 | `recordingDelivery`와 `nextRecordingStage` 기준으로 판정. `PASS2_CLOUD_SUBMIT`은 Redis 제출과 Cloud 폴링, `CLOUD_SUBMIT_REDIS_POLL`은 Cloud 제출과 Redis 폴링이다. `pass2_batch`·`pass2_cleanup` 잔여 작업도 확인 |
| 센서와 후처리 | `sensor_processing.cloud_task_id`, `analysis_summary.cloud_task_id`, `agentic_highlight_analysis.cloud_dispatch`, `cleanup_pending`, `hardsub_processing.queue_backend`, `injury_processing.queue_backend` 확인 |
| 수동 재개 | 실패한 Redis 소유 행은 별도 집계한다. 재개 가능한 입력과 성공 체크포인트를 보존하고 새 실행으로 전환하거나 지원 중단 사유를 표시한다. 기존 실행의 소유자를 일괄 변경하면 늦게 도착한 작업과 충돌한다. |

- 발행과 복구가 Redis를 다시 사용하는 경로를 `QueueInspector`, `enqueueFallback`, `resolvePendingChunks`, `recoverRecordingPendingDeliveries`, `recoverRecordingVideoAnalysis`, `recoverRecordingSegments`에서 확인한다.
- `internal/config/config.go`의 `REDIS_URL` 검증과 `cmd/server/main.go`·`cmd/worker/main.go`의 Asynq client/inspector 생성을 분리한다. Redis 주소 없이 API와 HTTP 워커를 시작하고 촬영·단일 업로드·수동 재개·복구를 검증한다. 활성 기능의 필수 큐가 빠지면 설정 단계에서 오류를 반환한다.
- 풀을 먼저 정지하고 실제 촬영과 장애 복구를 확인한다. 정지 직후 이상이 있으면 기존 리비전·풀을 복원하고 신규 발행을 중단한 상태에서 누락된 실행 ID를 대조한다.
- 검증 후 `infra/compute.tf`, `tasks_pilot.tf`의 Redis 참조와 워커 풀을 정리한다. 마지막에 `infra/redis.tf`의 Memorystore 및 `apis.tf`의 전용 API 의존성을 제거한다. Cloud SQL의 VPC 연결은 유지한다. Asynq Go 타입과 테스트 Redis DB 15 교체는 별도 정리 항목이다.

### 6. 확장 검증과 재구현 착수 조건

dev의 현재 최대 연결 예산은 API 10 + 풀 4 + HTTP 2 + 두 미디어 Job 합계 2 = 18이다. 풀 정지 시 기존 구성의 합계는 14이며 새 복구 주체와 리비전 중첩 비용을 별도 산정한다. HTTP 서비스는 최대 1개 인스턴스, 인스턴스당 요청 2개, DB 2개다. [연결 예산](agent-memory/db-connection-budget.md)을 확인하고, 두 세션 동시 촬영에서 청크 대기 시간·처리 시간 p95·큐 적체·`db_busy`·`wait_count_delta`·`wait_duration_delta_ms`를 측정한다.

Redis 주소와 워커 풀 없이 지원 대상 전체가 통과하면 5종을 사용 빈도에 따라 하나씩 재구현한다. 각 기능은 수동 재개, 취소, 구버전 응답 무시, 실패 구간만 재실행하는 테스트를 통과한 뒤 다시 연다.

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
terraform -chdir=infra fmt -check compute.tf merge_job.tf tasks_pilot.tf iam.tf variables.tf
git diff --check
```

세부 규칙은 [녹화 미디어 처리](agent-memory/recording-media-preparation.md), [영상 분석](agent-memory/video-analysis.md), [라이브 리플레이](agent-memory/live-replay.md)를 참조한다.
