# Phase 3A 청크 분석 재시도 코드 리뷰 — 2026-12-22

대상은 `sunjin/cloud-tasks` 브랜치의 `04958c0`과 리뷰 당시 스테이징된 변경 13개 파일이다. 녹화 v1의 `chunk:analysis-with-session`을 Cloud Tasks로 실행하는 경로를 검토했다. 아래 줄 번호는 리뷰 시점 기준이다.

**배포 전에 빈 응답 처리와 결과 저장 실패 시 중복 호출을 먼저 수정하는 것을 권장한다.** 재시도 지연과 복구 문제는 예약 시각을 저장하는 작업부터 함께 처리할 수 있다.

| 번호 | 우선순위 | 문제 | 확인 결과 |
| --- | --- | --- | --- |
| 1 | P1 | 빈 AI 응답이 자동 재시도를 건너뜀 | 공백 응답 1회 후 `FAILED` |
| 2 | P1 | 결과 저장 오류가 유료 분석을 다시 실행함 | 모델 호출 2회, 결과 1행 |
| 3 | P2 | 재시도 예약과 발행 사이에 지연 시간이 유실됨 | 복구 경로의 `ScheduleTime`이 빈 값 |
| 4 | P2 | Gemini의 `Retry-After`가 예약에 반영되지 않음 | 60초 요청에 약 15.08초 후로 예약 |
| 5 | P2 | 다른 실패가 겹치면 세션 정리 또는 웹 재개가 막힘 | 90분 초과 경합 재현, 입력 준비 복합 실패는 코드 확인 |

## 1. 빈 AI 응답이 첫 시도에서 최종 실패로 처리됨

Gemini가 정상 HTTP 응답에 공백 텍스트를 반환하면 `ErrChunkAnalysisEmpty`가 생성된다. 이후 `processChunkAnalysis`가 같은 문구로 새 오류를 만들어 반환하면서 `errors.Is` 판정이 실패한다. 로컬 재현 결과는 `ai_attempts=1`, 상태 `FAILED`, 발행 버전 유지였다. 후보나 응답 본문이 없는 경우에도 Gemini 클라이언트가 일반 오류인 `no content generated`를 반환한다.

**수정 방향** — 기존 오류를 그대로 반환하거나 `%w`로 감싼다. 후보·본문 누락은 종료 사유를 확인해 일시적 빈 응답과 명시적 차단을 구분한다.

관련 코드 · [chunk_frame_grid.go](../api/internal/worker/chunk_frame_grid.go#L193) · [chunk_analysis.go](../api/internal/worker/chunk_analysis.go#L130) · [client.go](../api/internal/gemini/client.go#L689) · [재시도 판정](../api/internal/worker/recording_chunk_analysis.go#L31)

- [ ] 공백 응답 후 정상 응답을 주면 2회째에 완료되고 결과는 1행이다.
- [ ] 일시적 빈 응답이 3회 연속 발생하면 해당 청크만 최종 실패한다.
- [ ] 빈 후보·본문 누락·명시적 차단을 각각 테스트한다.

## 2. 모델 응답을 받은 뒤 DB 저장 오류로 유료 호출이 반복됨

모델이 정상 결과를 반환한 직후 `chunk_analysis_results`의 첫 INSERT에 `io.ErrUnexpectedEOF`를 주입했다. 워커는 이를 재시도 가능한 네트워크 오류로 분류하고 새 발행 버전으로 분석을 다시 요청했다. 모의 `generateContent` 호출 2회, 저장 결과 1행, `ai_attempts=2`를 확인했다. 실제 과금액은 측정하지 않았다.

현재 재시도 판정은 입력 준비부터 결과 저장까지의 모든 오류에 적용된다. 결과가 커밋되기 전에 저장이 실패하면 기존 `COMPLETED` 행 확인만으로는 두 번째 모델 호출을 막을 수 없다.

**수정 방향** — 입력 준비, 모델 요청, 결과 저장의 오류를 구분한다. 이미 응답을 받았다면 기존 결과를 이용해 저장만 제한적으로 재시도한다. 커밋 여부가 불분명하면 같은 원본의 저장 결과를 먼저 조회한다. 유료 요청의 처리 여부를 판정할 수 없는 경우는 수동 재개로 보낸다.

관련 코드 · [모델 사용량 기록과 결과 저장](../api/internal/worker/chunk_analysis.go#L120) · [전체 작업 재시도 판정](../api/internal/worker/recording_chunk_analysis.go#L163) · [네트워크 오류 분류](../api/internal/worker/activity_review_retry.go#L358)

- [ ] 모델 성공 후 첫 INSERT만 실패하면 모델 호출 1회, 최종 결과 1행이다.
- [ ] 커밋 직후 연결이 끊겨도 이미 저장된 성공 결과와 사용량을 보존한다.
- [ ] 저장 재시도 한도 초과와 유료 요청 응답 유실을 각각 검증한다.

## 3. 재시도 예정 시각이 복구 과정에서 사라짐

`scheduleCloudChunkAnalysisRetry`는 발행 버전을 증가시키고 `ai_dispatched=false`, `ai_check_at=NULL`을 커밋한다. 15초 또는 30초 뒤의 예약 시각은 그 다음에 현재 워커의 메모리에서 계산한다. 이 사이 워커가 종료되거나 다른 청크의 완료 이벤트가 먼저 발행하면 일반 발행 경로가 지연 없이 같은 버전을 선점한다.

재시도 상태를 커밋한 직후 원래 발행을 생략하고 `DispatchRecordingMedia`를 실행했다. 생성 요청의 `ScheduleTime`이 비어 있었다.

**수정 방향** — 다음 실행 가능 시각과 발행 버전을 같은 DB 트랜잭션에서 기록한다. 최초 발행자, 다른 청크가 호출한 조율 작업, 주기적 복구가 모두 저장된 시각을 사용하도록 한다. Cloud Tasks 호출은 트랜잭션 커밋 후 수행한다.

관련 코드 · [재시도 상태 갱신](../api/internal/worker/recording_chunk_analysis.go#L217) · [예약 시각 계산](../api/internal/worker/recording_chunk_analysis.go#L170) · [일반 발행 경로](../api/internal/worker/recording_media.go#L233)

- [ ] 재시도 상태 커밋 직후 프로세스가 종료돼도 복구된 작업은 원래 예약 시각을 지킨다.
- [ ] 일반 발행과 복구가 동시에 실행되어도 같은 버전은 한 번만 선점한다.
- [ ] 예약 시각이 지난 뒤 복구할 때는 지연 시간을 다시 더하지 않는다.

## 4. Gemini가 요청한 대기 시간보다 일찍 재시도함

Gemini가 HTTP 429와 `Retry-After: 60`을 반환하도록 설정했을 때 다음 작업이 약 15.08초 뒤로 예약됐다. 두 번째 요청도 즉시 거절되면 기본 지연 15초와 30초를 합쳐 약 45초 만에 총 3회 시도를 소진할 수 있다.

**수정 방향** — `gemini.RetryAfterDuration(err)`로 대기 시간을 읽고 기본 지연과 비교해 더 긴 값을 사용한다. 3번에서 저장하는 예약 시각에 이 값을 반영한다. DB 연결 부족 시 HTTP 워커가 Cloud Tasks에 반환하는 `Retry-After: 30`은 별도 경로다.

관련 코드 · [청크 지연 계산](../api/internal/worker/recording_chunk_analysis.go#L24) · [헤더 추출 함수](../api/internal/gemini/client.go#L126) · [Activity Review 적용 예](../api/internal/worker/activity_review_retry.go#L251)

- [ ] `Retry-After: 60`이면 응답 수신 시점부터 최소 60초 뒤에 재시도한다.
- [ ] 헤더가 없거나 잘못된 경우 기본 지연 15초와 30초를 적용한다.
- [ ] 첫 번째 요청에서 헤더가 5초여도 기본 지연 15초를 지킨다.

## 5. 복합 실패 시 세션 정리 또는 웹 재개가 막힘

### 5A. 90분 초과 판정과 청크 재시도 발행이 겹치는 경우

재시도 상태 커밋 직후, 다음 작업을 발행하기 전에 병합 영상 길이가 90분을 초과하도록 조율 작업을 실행했다. 부모가 `FAILED/duration`으로 전환되면 새 청크 발행이 차단된다. 이때 `ai_dispatched=false`, `ai_check_at=NULL`, 결과 0행이 남았다. 복구 루프는 이 청크를 조회하지 않고 조율 작업은 청크 종료를 계속 기다린다.

**수정 방향** — 길이 초과가 확정되면 발행 전인 청크를 종료 처리하고, 이미 실행 중인 결과와 병합 영상을 보존한다. 부분 활동 요약 게시까지 마친 세션은 복구 대상에서 빠지도록 한다.

관련 코드 · [발행 조건](../api/internal/worker/recording_chunk_analysis.go#L88) · [길이 초과 처리](../api/internal/worker/recording_media.go#L1026) · [복구 대상 조회](../api/internal/worker/recording_media.go#L1296)

- [ ] 길이 초과와 재시도 발행 순서를 바꿔도 미발행 청크가 영구 대기하지 않는다.
- [ ] 병합 재생과 부분 활동 요약이 유지되고 유료 후속 분석과 반복 조율이 종료된다.

### 5B. 청크 AI와 분석 입력 준비가 함께 실패하는 경우

코드 검토에서 확인한 경로다. 청크 AI가 실패하고 분석용 영상 준비도 시도 한도를 소진하면 부모 상태는 `FAILED/analysis_preparation`이 된다. 청크 재개 경로는 분석 입력이 준비돼야 열리며, 현재 `can_retry`는 `analysis_preparation`을 처리하지 않는다. 웹 버튼이 숨겨지고 `activity_dispatched=false`가 유지되면 복구 루프가 같은 작업을 반복할 수 있다.

**수정 방향** — 입력 준비 실패부터 웹에서 재개할 수 있게 하고, 재개 시 이력 상태를 `PENDING`으로 전환한다. 입력 준비가 끝나면 남은 청크 실패를 다시 판정하고 실패한 청크만 수동 재개할 수 있게 한다.

관련 코드 · [준비 실패 기록](../api/internal/worker/recording_media.go#L1144) · [재개 가능 여부](../api/internal/controllers/session_analysis_handlers.go#L161) · [이력 상태 갱신](../api/internal/controllers/recording_media_handlers.go#L694) · [웹 버튼](../web/src/history/SessionDetailPage.tsx#L1280)

- [ ] 두 단계의 실패 순서와 관계없이 사용자가 웹에서 다음 복구 작업을 확인할 수 있다.
- [ ] 입력 준비 재개 후 기존 병합 영상과 성공한 청크를 재사용한다.
- [ ] 남은 청크가 모두 성공하면 전체 분석이 한 번만 시작된다.

## 검증 기록과 후속 작업

리뷰 시점에 기존 워커 65개, 컨트롤러 17개, 웹 11개 테스트와 `go vet`, Terraform 형식 검사, `git diff --check`가 통과했다. 별도로 Go `-overlay`를 이용한 임시 통합 테스트 5개에서 1~4번과 5A의 증상을 재현했다. 임시 테스트는 실행 후 정리했다.

수정 시 [워커 테스트](../api/internal/worker/recording_chunk_analysis_test.go), [컨트롤러 통합 테스트](../api/internal/controllers/recording_media_handlers_integration_test.go), [웹 테스트](../web/test/historyMissingInputs.test.tsx)에 위 회귀 시나리오를 추가한다. 배포와 사용자 실행 리플레이 절차는 [Cloud Tasks 이관 인수인계](cloud-tasks-migration-handoff.md)를 따른다.
