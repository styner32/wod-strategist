# Gemini API 비용 최적화 구현 계획

작성일: 2026-12-01  
상태: **Phase 1, 2, 3 및 Section 5 코드·인프라 구현 완료 — Dev 배포 및 실측 스모크 검증 대기 (`2026-12-02` 갱신)**

---

## 1. 배경 및 현재 비용 기준선

### 1.1 이미 완료된 조치
1. **Pass 2 `GEMINI_THINKING_LEVEL` 하향 (`HIGH` → `MEDIUM`)**
   - `infra/variables.tf`, `infra/terraform.tfvars.example` 수정 및 `terraform apply` 완료 (`wod-strategist-worker-dev`).
   - 2026-11-30에 발생한 `gemini-4-carbon` 32,768 토큰 `MAX_TOKENS` 실패 8건(순수 낭비 ~$3.59, 12/1 단가 기준 ~$7.18) 해소 및 Carbon 추론 토큰 절감.
2. **텍스트/이미지 파싱 OpenAI 라우팅**
   - 로컬 커밋 `39bd15c`, `55ad980`에서 텍스트·이미지 파싱을 OpenAI로 분기 처리 진행 중.

### 1.2 최근 1주일(`2026-11-25` ~ `2026-12-01` KST) 실측 × 12/1 단가 기준 비용 구조
*(단가 기준: `gemini-4-carbon` $4/$20, `gemini-4-hydrogen` $1.5/$7.5 per 1M input/output, 캐시 할인 미반영)*

총 예상 주간 비용: **$97.91 (약 135,118원)** (`WOD` 71.9% / `WARMUP` 28.0%)

| 태스크 | 모델 | 호출 수 | 예상 비용 (비중) | 입력 / 답변 / 추론 비용 | 비고 |
|---|---|---:|---:|---|---|
| `video:segment` (`WOD`) | `gemini-4-carbon` | 57 | **$34.40 (35.1%)** | $8.62 / $4.77 / $21.01 | `MEDIUM` 하향 적용 완료 |
| `chunk:analysis` | `gemini-4-hydrogen` | 876 | **$26.70 (27.3%)** | $13.89 / $2.26 / $10.55 | Hydrogen 모델 유지 |
| `video:segment` (`WARMUP`) | `gemini-4-carbon` | 22 | **$14.02 (14.3%)** | $5.61 / $1.90 / $6.51 | **Phase 1 대상** |
| `activity:review` | `gemini-4-hydrogen` | 270 | **$13.58 (13.9%)** | $4.90 / $0.81 / $7.86 | **Phase 3 (Batch) 1차 대상** |
| `video:wod-start` | `gemini-4-hydrogen` | 5 | **$2.82 (2.9%)** | **$2.64** / $0.01 / $0.17 | **Phase 2 대상** |
| `highlight:agentic` | `gemini-4-hydrogen` | 64 | **$2.34 (2.4%)** | $1.27(input+tool) / $0.50 / $1.66 | 캐시 미차감 기준 |
| 기타 텍스트/이미지 파싱 | `gemini-4-hydrogen` | 89 | **$3.89 (4.0%)** | - | OpenAI 라우팅 별도 진행 중 |

### 1.3 정책 제약 사항
- 영상/청크 분석 기본 모델은 **`gemini-4-hydrogen`을 유지**한다 (Flash Lite 등으로 다운그레이드하지 않음).
- `WOD` Pass 2 정밀 분석 품질은 유지하되, `WARMUP` 등 느린/저강도 세션은 기본 경량화 후 **필요 시 상위 모델(`gemini-4-carbon`)로 재평가할 수 있는 경로**를 제공한다.

---

## 2. Phase 1: `WARMUP` Pass 2 경량화 (`gemini-4-hydrogen` + `2 FPS`) 및 상위 모델 재평가 옵션

> **구현 상태 (완료)**: `WithSegmentFPS`, `GEMINI_WARMUP_PASS2_FPS` (기본 `2.0 FPS`), `resolvePass2SegmentOptions`, `SessionReanalysisPanel` 모델 선택 UI(`gemini-4-carbon` / `gemini-4-hydrogen`) 및 단위/통합 테스트 반영 완료.

- **목표 및 예상 절감**: `WARMUP` Pass 2 비용 **~80% 절감** (주간 **$14.02 → ~$2.5~3.0**, 약 **-$11/주**)
- **근거**: 웜업은 모빌리티/저속 동작 비중이 높아 5 FPS + `gemini-4-carbon`이 과도함.

### 2.1 변경 계획

1. **`api/internal/gemini/client.go` — 세그먼트 FPS 컨텍스트 옵션 추가**
   - 현재 `AnalyzeSegmentWithModelAndImages`는 `fps := float64(5)`가 하드코딩되어 있음.
   - 기존 `WithThinkingLevel(ctx, level)` 패턴을 따라 `WithSegmentFPS(ctx context.Context, fps float64) context.Context` 헬퍼를 추가.
   - 컨텍스트에 값이 없으면 기존 기본값 `5.0`을 유지하므로 `GeminiClient` 인터페이스 및 기존 모킹 테스트와 100% 호환됨.

2. **`api/internal/worker/video_analysis.go` — `WARMUP` Pass 2 모델/FPS 라우팅**
   - `handleVideoAnalysisTwoPass` 내 세그먼트 분석 호출 시 `NormalizeWorkoutType(p.WorkoutType) == WorkoutTypeWarmup`이면:
     - 모델을 `gemini.ModelHydrogen4`로 지정 (`WOD` 및 기타 타입은 기존 `gemini-4-carbon` 유지).
     - `gemini.WithSegmentFPS(ctx, warmupPass2FPS)` (`2.0`) 적용 (`5 FPS → 2 FPS`로 입력 비디오 토큰 60% 감소).
   - `Pass 2: Analyzing segment` 로그에 실제 `fps`와 `model`이 기록되도록 보강.

3. **`api/internal/worker/session_debug_reanalysis.go` — 상위 모델 재평가 보장**
   - 전체 세션 재분석(`POST /api/v1/sessions/:session_id/reanalyses`)은 이미 `run.Model` 선택을 지원하며(`resolveReanalysisModelWithDefault`), 미지정 시 기본값이 `gemini-4-carbon`임.
   - `WARMUP` 세션을 `gemini-4-carbon`(또는 명시적 모델)으로 재분석할 때 `WARMUP` 기본 경량화(`Hydrogen` + `2 FPS`)가 재분석 요청을 덮어쓰지 않고, 프레임 그리드 / 5 FPS 비디오 폴백으로 정밀 재평가된 뒤 `/apply`로 메인 결과를 교체할 수 있음을 보장.

4. **`web/src/history/components/SessionReanalysisPanel.tsx` — 모델 선택 UI 노출**
   - 현재 `historyApi.createSessionReanalysis(..., undefined, ...)`로 `model`을 `undefined` 고정 전달 중.
   - 재분석 패널에 모델 선택 UI 추가:
     - `정밀 재분석 (Gemini 4 Carbon)` — 기본값 (`gemini-4-carbon`)
     - `표준 재분석 (Gemini 4 Hydrogen)` (`gemini-4-hydrogen`)
   - 이를 통해 `WARMUP`에서 놓친 동작/자세가 있을 때 사용자가 원클릭으로 상위 모델 재평가를 실행하고 메인 세션에 `Apply` 가능.

### 2.2 검증 계획
- Go (Ginkgo/Gomega):
  - `api/internal/gemini/`: `WithSegmentFPS` 적용 시 `VideoMetadata.FPS` 와이어 페이로드 검증, 미지정 시 `5` 유지 검증.
  - `api/internal/worker/`: `WorkoutTypeWarmup` Pass 2가 `gemini-4-hydrogen` + `fps=2`로 요청되는지, `WorkoutTypeWOD`는 `gemini-4-carbon` + `fps=5`를 유지하는지, `HandleSessionDebugReanalysisTask`에서 명시적 `gemini-4-carbon` 요청이 정상 동작하는지 검증.
- Web: `SessionReanalysisPanel` 모델 선택 파라미터 전달 단위 테스트.
- 문서: `docs/agent-memory/video-analysis.md` 업데이트.

---

## 3. Phase 2: `video:wod-start` 구간 축소 + Pass 1/심박수 연동 + `MediaResolutionLow`

> **구현 상태 (완료)**: `WithVideoInterval`/`WithMediaResolution`, 단일 `segments[0]` 후보 `±30s`(최대 60초) 윈도우 검증 + `MediaResolutionLow` + `1 FPS` + `ThinkingLevel: LOW` 적용 및 윈도우 밖 타임스탬프 거부/미해결(`unresolved`) 가드레일 반영 완료 (`segments[1]` 자동 재시도 없이 앞 세트 보호).

- **목표 및 예상 절감**: `video:wod-start` 비용 **~95% 절감** (WOD 1회당 **$0.55~$0.71 → ~$0.01~0.02**, 주간 **-$2.7/주**)

### 3.1 실측 근거 (DB 검증)
최근 WOD 6건의 `analysis_results.session_score->'wod_start'` vs `chunk_analysis_results` 첫 활성 운동 청크 시작(`first_active_chunk_start`) 대조 결과:

| Session ID | Pass 1 첫 활성 청크 | 최종 `wod_start` | 차이 | 영상 전체 길이 |
|---|---:|---:|---:|---:|
| `WOD-20261130-01M8N1K7XBNPCMT6SZVYMB8FP3` | `148.57s` | `149s` | `+0.43s` | `1529.4s` (25.5m) |
| `WOD-20261130-01M8MR04R7CCVZ8CMWWPKBF0M6` | `0.00s` | `5s` | `+5.00s` | `424.7s` (7.1m) |
| `WOD-20261127-01M8DAE704X5RD3KCRGVZP8DRY` | `79.23s` | `85s` | `+5.77s` | `1116.9s` (18.6m) |
| `WOD-20261123-01M8315ZV9EW7V2QAYGJXMB97K` | `227.93s` | `228s` | `+0.07s` | `904.3s` (15.1m) |
| `WOD-20261120-01M7V9TQ5VB71TDGRNG68EP3ZD` | `485.33s` | `489s` | `+3.67s` | `1465.7s` (24.4m) |
| `WOD-20261119-01M7RPZ6CWZ8KW0WP6P5J4T3D8` | `148.57s` | `149s` | `+0.43s` | `1151.8s` (19.2m) |

6건 모두 최종 시작 시점이 **Pass 1 첫 활성 청크 시작으로부터 `+0.07s ~ +5.77s` 이내**에 위치함에도, 현재 `QueryVideoFlash`는 전체 25분 영상을 `MediaResolutionHigh`로 전송하고 있음.

### 3.2 변경 계획

1. **`api/internal/gemini/client.go` — `QueryVideoFlash` 구간·해상도·FPS·Thinking 제어**
   - 컨텍스트 옵션(예: `WithVideoInterval(start, end)`, `WithMediaResolution(res)`, `WithSegmentFPS(fps)`, `WithThinkingLevel("LOW")`)을 `QueryVideoFlash`가 반영하도록 확장.
   - `VideoMetadata{StartOffset, EndOffset, FPS}` 지정 시 기존 `exactSegmentOffsetsTransport`를 통해 정확한 오프셋이 직렬화되도록 보장.

2. **`api/internal/worker/wod_evaluation.go` — 후보 윈도우 축소 및 다중 신호 결합**
   - **탐색 윈도우 계산**:
     - Pass 1 첫 세그먼트 시작 `candidate := convertToSeconds(segments[0].Start).Seconds()` 기준,
     - `winStart := max(0, candidate - 30s)`, `winEnd := min(videoDuration, min(firstSegEnd, candidate + 30s))` (최대 **60초** 구간; 단 `firstSegEnd`가 짧으면 앞쪽 대기 확인을 위해 최소 `min(videoDuration, candidate + 15s)` 보장).
   - **Pass 1 + 심박수 컨텍스트 주입**:
     - 기존 `wodHRStartContext` (`candidate ± 60s` 검증된 HR 시계열) 유지 및 프롬프트에 Pass 1 직전 청크 요약(휴식/대기 여부, 첫 운동 종목명, 후보 구간 절대 초 범위)을 함께 제공.
     - `MediaResolutionLow` + `1 FPS` + `ThinkingLevel: "LOW"`로 해당 ~60초 구간만 시각 재검증.
   - **폴백 제한**:
     - 1차 윈도우(`segments[0]`)에서 앞선 짧은 동작이 연습/준비로 판정되어 `unresolved`가 나오면, 다음 세그먼트(`segments[1]`) 주변 최대 60초 윈도우로 **최대 1회만** 추가 확인(25분 전체 스캔 폴백은 제거).
   - **불변조건 유지 (`docs/agent-memory/wod-training-load.md`)**:
     - 반환 시각이 반드시 원본 영상 절대 초 기준이며 `startCoveredBySegment(seconds, segments)`와 `preceding_activity == "rest_setup"` (0초 제외) 검증을 통과해야 함.
     - 심박수는 보조 근거로만 사용하며 심박수 단독으로 시작점을 확정하지 않음.

### 3.3 검증 계획
- Go (Ginkgo/Gomega) `api/internal/worker/wod_evaluation_test.go`:
  - 0초 시작, 8분 대기 후 시작(`485s` 후보), 심박수 포함/미포함 케이스 검증.
  - `QueryVideoFlash` 요청 바디에 `MediaResolutionLow`, `VideoMetadata.StartOffset/EndOffset`, `FPS=1`, `ThinkingLevel=LOW`가 포함되는지 검증.
  - 1차 `unresolved` 시 `segments[1]` 제한 윈도우 폴백 및 25분 전체 미전송 검증.
- 문서: `docs/agent-memory/wod-training-load.md` 업데이트.

---

## 4. Phase 3: Gemini Batch API (50% 단가 할인) 도입

> **구현 상태 (코드·인프라 완료, Dev 실측 스모크 대기)**:
> - 별도 DB 마이그레이션 없이 `sessions.activity_review_attempts` JSONB 원장에 배치 작업·폴링 리스·취소 대기열(`pending_cancel_jobs`)·`sync_only` 상태를 영속화하여 `activity:review` 비동기 **Submit → `asynq.ProcessIn` 지연 Poll/Finalize** 파이프라인 구현 (`activity_review_retry.go`).
> - `video:segment` (`video_analysis.go`)도 모델별/크기별(`8 MiB`/`10개`) 인라인 배치 + 동기 폴백으로 연동 (`runInlineBatchJob`은 context-aware `10s → 15s → 30s` 백오프 및 `JobStatePartiallySucceeded` 디코딩 지원).
> - `cost.IsBatchTaskType` (`*:batch` 접미사)으로 50% 단가 할인을 자동 반영하며, Terraform(`enable_gemini_batch`, `gemini_batch_enabled_tasks`, `gemini_batch_timeout`) 연결 완료.
> - **남은 확인**: Dev 배포 후 `make test-live`로 실제 `Batches.Create`/`Get` 지원, `usageMetadata` 반환, 실제 완료 지연 시간(p50/p95) 확인.

- **목표 및 예상 절감**: 비동기 후처리 워크로드 단가 **50% 절감**
  - `activity:review` ($13.58/주 → **~$6.8/주**)
  - `WARMUP` Pass 2 (Phase 1 적용 후 추가 50% 절감)
  - (선택) `WOD` Pass 2 ($34.40/주 → opt-in 적용 시 **~$17/주**)

### 4.1 사전 스모크 검증 (구현 착수 전 필수)
- 현재 `api/internal/gemini/client.go`에 존재하는 `AnalyzeSegmentsBatch`는 프로덕션 워커에서 미사용 상태이며, 실제 Batch API 동작 확인이 선행되어야 함.
- Dev 환경에서 `google.golang.org/genai v1.71.0`의 `Batches.Create` / `Batches.Get` 스모크 검증:
  1. 인라인 멀티모달 요청(`InlineData` 프레임 그리드 JPEG 및 `FileData` + `VideoMetadata` 구간 오프셋/FPS) 지원 여부.
  2. 응답 내 `usageMetadata`(prompt / candidate / thoughts / cached 토큰) 누락 없이 반환되는지 확인.
  3. 실제 완료 지연 시간(p50/p95 turnaround) 측정 — 비동기 폴링 주기 및 사용자 SLA 판단.

### 4.2 비동기 Submit + Poll 2단계 아키텍처
Batch Job은 수 분 이상 소요될 수 있으므로 Cloud Run WorkerPool 고루틴/Asynq 워커 슬롯을 점유 대기하지 않도록 분리 설계:

1. **DB 영속화 (신규 마이그레이션)**
   - `gemini_batch_jobs` (또는 전용 상태 테이블) 추가: `id`, `session_id`, `profile_id`, `task_type`, `batch_name` (`batches/...`), `model`, `status` (`SUBMITTED`/`RUNNING`/`SUCCEEDED`/`FAILED`/`FALLBACK`), `request_keys` / 윈도우 매핑 JSONB, `usage_recorded`, `submitted_at`, `expires_at`.
2. **`api/internal/gemini/batch.go` — Batch Submit / Poll 클라이언트**
   - `CreateSegmentBatch` / `CreateFrameGridBatch` / `GetBatchStatus` 구현.
   - `GenerateContentConfig`에 `ThinkingConfig`, `MediaResolution`, `MaxOutputTokens` (Carbon/Argon 32K) 동일 적용.
   - 완료 응답 파싱 시 각 아이템별 `TokenUsage`를 추출하고 `request_key` 기반으로 `cost.RecordUsage` 중복 방지 기록.
3. **Asynq Submit → Poll 태스크 흐름**
   - **Submit 단계**: 세션의 독립 윈도우(`activity:review` 15~50개 배치 또는 `WARMUP` Pass 2 세그먼트)를 1개의 Batch Job으로 제출 후 DB 기록, `batch:poll` 태스크를 `asynq.ProcessIn(30 * time.Second)`로 enqueue.
   - **Poll 단계**: `Batches.Get`으로 상태 확인 → 진행 중이면 백오프(`30s → 60s`)로 재큐잉.
   - **타임아웃 / 실패 폴백**: 지정 대기 한도(예: 20~30분) 초과 또는 Batch 실패 시 기존 동기 경로로 안전 폴백(이미 완료된 윈도우가 있으면 재사용).
4. **단계적 Feature Flag 롤아웃**
   - **1차 (`ENABLE_BATCH_ACTIVITY_REVIEW`)**: 이미 프로비저널 카운트가 먼저 표시되는 비동기 후처리이고 세션당 호출 수(15~50건)가 가장 많아 최적.
   - **2차 (`ENABLE_BATCH_WARMUP_PASS2`)**: `WARMUP` Pass 2 세그먼트.
   - **3차 (`ENABLE_BATCH_WOD_PASS2`, 선택)**: 1·2차의 실제 응답 지연과 UX 영향을 확인한 뒤 opt-in 적용 검토.
5. **비용 추정 계산 반영 (`api/internal/cost/cost.go`)**
   - Batch로 처리된 `token_usages` 행(`usage_metadata` 내 `serviceTier` 또는 `task_type`/배치 플래그)에 50% 단가 할인을 반영해 세션/계정 비용 UI 정확도 유지.

---

## 5. 병행 검토 가능한 추가 경량 최적화 (구현 완료)

| 항목 | 이전 상태 | 구현된 변경 | 예상 추가 절감 |
|---|---|---|---|
| `GEMINI_THINKING_CHUNK` | `infra/variables.tf` 기본값 `MEDIUM` | `infra/variables.tf` 기본값을 `LOW`로 하향 ([video-analysis.md](agent-memory/video-analysis.md) 권장값) | **-$5 ~ $7 / 주** |
| `activity:review` ThinkingLevel | `activity_review.go`에 `"MEDIUM"` 하드코딩 | `GEMINI_THINKING_ACTIVITY_REVIEW` (기본 `LOW`) 설정화 및 `LOW` 하향 (`Worker.ActivityReviewThinkingLevel`) | **-$3.5 ~ $5 / 주** (Batch 전 기준) |
| `WOD` Pass 2 적응형 FPS | 모든 종목 `5 FPS` 고정 | `adaptivePass2FPS`: 순환/캐리/Yoga `2 FPS`, 스텝/벽걷기 `3 FPS`, 고속/혼합/미인식 `5 FPS` 유지 | WOD Carbon 입력 **30~50% 절감** |

---

## 6. 착수 전 결정 사항 (Open Decisions)

다른 작업과 함께 일정/범위를 조율하기 전 확정할 항목:

1. **Phase 1 (`WARMUP`) FPS**: `2.0 FPS`(권장) vs `1.0 FPS`
2. **Phase 2 (`video:wod-start`) 범위**:
   - **(A, 권장)** Pass 1 첫 운동 후보 ±30초(최대 60초)만 `MediaResolutionLow` + `1 FPS`로 시각 재검증 (`~$0.01~0.02`/WOD, 기존 시각 검증 불변조건 유지)
   - **(B)** Pass 1 청크 + 심박수만으로 영상 호출 없이(`$0`) 확정 (앞쪽 연습 동작 오인 위험 존재)
3. **Phase 3 (Batch API) 허용 지연 SLA**: `activity:review` / `WARMUP Pass 2` 비동기 완료 허용 시간(예: 10~20분) 및 `WOD Pass 2` 포함 여부
4. **병행 항목 포함 여부**: Phase 1 배포 시 `GEMINI_THINKING_CHUNK=LOW` 및 `activity:review` `LOW` 하향을 함께 포함할지 여부

---

## 7. 후속 검토 TODO

- [ ] **Gemini Decisions API (`gemini-decision-1`) 하이브리드 프리필터 검토**
  - **배경**: `gemini-decision-1` (`POST /v1beta/decisions`, Beta)은 비디오 입력을 지원하며 입력 $0.10 / 1M 토큰 · 출력 토큰 0($0)으로 닫힌 선택지(`noul` / `choice` / `score`)를 단일 prefill pass로 판별 가능.
  - **적용 범위 (청크 전체 대체 불가, 앞단 게이트/일부 분류 전용)**:
    - 실시간 청크 앞단에서 `has_exercise` / `activity_state` / `target_visible`을 저비용·저지연으로 먼저 판별해 명확한 휴식·걷기·이탈 청크의 `gemini-4-hydrogen` 호출 생략 검토.
    - `capture_assessment` (`good` / `needs_adjustment` + 6개 `issue` enum) 등 닫힌 선택지 판정 분리 검토.
  - **제약 사항**: `Structured outputs` · `Text generation` · `Batch API` · `Context Caching` · `Thinking` 미지원, 현재 `google.golang.org/genai` Go SDK 래퍼 미제공(`net/http`로 `/v1beta/decisions` 직접 호출 필요).
