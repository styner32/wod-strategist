# 청크 분석 코드 리뷰 — 2026-12-14

`sunjin/refactor-chunk-analysis` 브랜치의 `bfd763c`, `ef1c09f` 두 커밋을 검토했다. 비교 범위는 `abc4401..ef1c09f`이며 미커밋 변경은 제외했다. 아래 행 번호는 `ef1c09f` 기준이다.

**머지 보류를 권장한다.** P1 세 건은 첫 세트가 분석에서 빠지거나 이미 실행 중인 배치의 결과를 회수하지 못하는 문제다. 아래 체크박스는 수정 후 확인할 기준이다.

| 번호 | 우선순위 | 문제 | 커밋 | 확인 방법 |
|---|---|---|---|---|
| 1 | P1 | 모호한 시작점 응답으로 첫 세트 제외 | `ef1c09f` | 임시 테스트 3건 |
| 2 | P1 | 긴 후보의 뒷부분을 확인하지 않고 다음 세트로 이동 | `ef1c09f` | 임시 테스트 1건 |
| 3 | P1 | 동기 재시도 준비 실패로 진행 중인 배치의 폴링 누락 | `bfd763c` | 코드 경로 검토 |
| 4 | P2 | 중량만 확인해도 관측된 반복 횟수 유실 | `bfd763c` | 임시 테스트 1건 |
| 5 | P2 | 세트 끝의 휴식 시간을 운동 부하에 포함 | `bfd763c` | 임시 테스트 1건 |
| 6 | P2 | 시작점 보정 후 영상 조회 범위 이탈 | `ef1c09f` | 임시 테스트 1건 |
| 7 | P3 | 제거된 Unknown 청크가 Pass 2 FPS에 영향 | `bfd763c` | 임시 테스트 1건 |

## P1 · 머지 전 수정 권장

### 1. 시작점이 불명확해도 첫 세트를 건너뛴다

[wod_evaluation.go 359행](../api/internal/worker/wod_evaluation.go#L359) · `probeWODStartCandidate`

프롬프트는 운동 시작을 특정할 수 없을 때도 `seconds: null`을 반환하도록 한다. 현재 코드는 `Seconds == nil`이면 대상 선수 확인 여부와 근거를 검사하기 전에 다음 후보로 넘어간다.

첫 후보가 60~90초, 다음 후보가 240~270초일 때 아래 세 응답을 각각 첫 응답으로 사용했다. 세 경우 모두 두 번째 응답에서 243초를 시작점으로 확정했고, `trimWODSegments`는 243~270초만 남겼다.

- 선수가 이미 운동 중이지만 시작을 볼 수 없는 응답 `{"seconds":null,"target_confirmed":true,"preceding_activity":"exercise","evidence":"target mid-set, start obscured"}`
- 필수 필드가 없는 빈 객체 `{}`
- JSON 값 `null`

**수정 방향** — 대상 선수의 운동이 없었다는 근거가 명확한 경우에만 다음 후보를 조회한다. 응답 형식 오류와 시작점 불명확을 구분하고 두 경우 모두 기존 구간을 보존한다.

- [ ] 위 세 응답은 `unresolved`로 처리하고 첫 세트를 유지한다.
- [ ] 짧은 첫 후보 전체에서 배경 인물만 확인된 경우에는 다음 후보를 조회할 수 있다.

### 2. 긴 후보의 앞부분만 확인하고 나머지 구간까지 제외한다

[wod_evaluation.go 108행](../api/internal/worker/wod_evaluation.go#L108) · `wodStartCandidateWindow` / [196행](../api/internal/worker/wod_evaluation.go#L196) · `detectWODStart`

첫 후보가 60~150초이면 최초 조회는 30~90초에 그친다. 여기서 배경 인물만 확인되면 90~150초를 건너뛴다. 실제 운동이 95초에 시작했다면 다음 후보의 243초를 시작점으로 확정하는 순간 첫 세트가 사라진다. 첫 응답이 정확해도 발생한다.

**수정 방향** — 후보가 조회 범위보다 길면 남은 조회 횟수로 뒷부분을 먼저 검사한다. 최대 4회 안에 확인하지 못하면 `unresolved`를 유지한다.

- [ ] 미확인 구간이 남아 있는 동안 뒤쪽 후보를 시작점으로 확정하지 않는다.
- [ ] 최대 4회 제한을 지키고, 근거가 부족하면 원래 운동 구간을 모두 보존한다.

### 3. 동기 재시도 준비가 실패하면 진행 중인 배치의 다음 폴링이 누락된다

[activity_review_retry.go 997행](../api/internal/worker/activity_review_retry.go#L997) · [GCS 읽기 1032행](../api/internal/worker/activity_review_retry.go#L1032) · [폴링 등록 1387행](../api/internal/worker/activity_review_retry.go#L1387)

1. 배치 A는 실행 중이고 배치 B의 일부 구간은 동기 재시도가 필요하다.
2. `recordActivityReviewBatchPolled`가 A의 다음 폴링을 DB에 `reserved`로 기록한다.
3. 동기 처리할 구간이 있어 즉시 큐에 등록하는 분기를 건너뛴다.
4. B의 영상 다운로드나 임시 파일 복사가 실패하면 `dispatchPoll()` 전에 반환한다.

오류 정리 경로는 작업 점유를 해제하고 실패를 기록한다. A를 다시 조회할 작업은 큐에 등록되지 않는다. [Cloud Tasks 설정](../infra/tasks_pilot.tf#L13)이 `max_attempts = 1`이므로 A가 완료돼도 수동 재개가 필요할 수 있다.

**수정 방향** — 미디어 처리 전에 폴링을 등록하거나, 오류로 반환할 때도 현재 실행의 유효한 예약을 큐에 등록한다. 취소되거나 교체된 실행은 제외하고 `RunSeq`와 `BatchPollSeq`로 중복을 방지한다.

- [ ] 실행 중인 A와 동기 재시도할 B를 함께 준비한 뒤 GCS 읽기 실패를 발생시킨다.
- [ ] A의 후속 작업이 큐에 정확히 하나 존재하고 DB의 예약 시각과 큐 실행 시각이 일치한다.

## P2 · 분석 정확도

### 4. 중량만 확인하면 관측된 반복 횟수가 사라진다

[observation_load.go 320행](../api/internal/fatigue/observation_load.go#L320) · `loadIntervals`

확정 구간을 새로 만들 때 `RepEvents`를 버린다. 사용자가 중량만 확인해 `reps == nil`이면 반복 횟수 기반 계산에서 시간 기반 추정으로 바뀐다.

Squat Clean을 30초씩 두 세트, 세트당 10회 수행한 조건으로 재현했다. 첫 번째 세트의 55kg 확인값은 미확정 두 번째 세트에도 적용된다.

| 55kg 확인 상태 | 대퇴사두근 원시 부하(`quads_squat`) |
|---|---:|
| 두 세트 모두 미확정 | 29.70 |
| 첫 세트만 확인 | 24.75 |
| 두 세트 모두 확인 | 19.80 |

**수정 방향** — 완료 기록에 직접 입력한 횟수가 없으면 확정 구간에 속하는 동일 운동의 관측 완료 횟수를 사용한다. 직접 입력한 횟수를 우선하고, 휴식이나 미완료로 정정된 구간은 제외한다.

- [ ] 실제 `workoutprogress.Confirm` 결과처럼 `StartSecs`와 `EndSecs`가 있는 기록으로 검증한다. [기존 테스트 508행](../api/internal/fatigue/observation_load_test.go#L508)의 수동 생성 기록은 두 값이 빠져 있다.
- [ ] 첫 세트만 55kg으로 확인한 결과와 두 세트 모두 같은 중량으로 확인한 결과가 일치한다. 경계에 걸친 반복은 한 번만 센다.

### 5. 동일한 운동과 휴식이 측정 방식에 따라 두 배 차이 난다

[observation_load.go 335행](../api/internal/fatigue/observation_load.go#L335) · [benchmarks.go 632행](../api/internal/workoutprogress/benchmarks.go#L632)

Row 30초 뒤에 명시적인 휴식 30초가 이어지는 60초 전체를 확인했다. `Confirm`은 뒤쪽 휴식을 포함한 `set`을 허용하지만 부하 계산은 `window`에서만 휴식을 차감한다.

| 측정 방식 | 계산에 사용한 시간 | 심폐 원시 부하(`cardio_metabolic`) |
|---|---:|---:|
| `set` | 60초 | 9.90 |
| `window` | 30초 | 4.95 |

**수정 방향** — 운동을 기준으로 구간을 확정할 때 명시된 휴식을 양쪽 방식에서 일관되게 제외하거나, 앞뒤 휴식을 포함하는 `set` 입력을 거부한다.

- [ ] 같은 운동에 대해 허용되는 두 측정 방식의 실제 운동 시간은 모두 30초다. 앞쪽 휴식도 같은 기준으로 검증한다.

### 6. 시작점 보정 결과가 조회 범위를 벗어난다

[wod_evaluation.go 375행](../api/internal/worker/wod_evaluation.go#L375) · `resolveWODStartInSegments`

조회 구간이 `[30, 75)`초이고 응답이 74.5초일 때, 다음 운동 구간 시작인 75.2초가 1초 허용 범위에 들어온다. 원래 응답만 검증하므로 조회하지 않은 75.2초가 최종 시작점으로 확정된다.

**수정 방향** — 보정된 최종값에도 조회 구간과 영상 길이, 선행 휴식 조건을 적용한다.

- [ ] 보정 결과가 조회 종료 시각과 같거나 더 늦으면 시작점을 확정하지 않는다. 조회 범위 안에서의 유효한 보정은 유지한다.

## P3 · 분석 비용

### 7. 시작점 앞에서 제거된 Unknown 청크가 Pass 2 FPS를 높인다

[pass2_split.go 311행](../api/internal/worker/pass2_split.go#L311) · [video_analysis.go 2397행](../api/internal/worker/video_analysis.go#L2397)

0~10초가 Unknown이고 10~120초가 Row인 연속 구간에서 시작점을 10초로 확정했다. 남은 110초는 모두 Row다. 150초 이하 구간을 분할하지 않고 복사하는 경로가 기존 `hasUnknownMovement = true`를 유지해 기본 5 FPS를 사용한다.

**수정 방향** — 분할 여부와 관계없이 시작점 적용 후 실제 분석 구간에 남은 청크로 운동 불확실성을 다시 계산한다.

- [ ] Row만 남으면 2 FPS를 사용한다. Unknown이 일부라도 남으면 기본 5 FPS를 유지한다.

## 별도 배포 리스크 · OpenAI 키 교체 후 롤백

[compute.tf 50행](../infra/compute.tf#L50) · [API 버전 참조](../infra/compute.tf#L116) · [HTTP 워커 버전 참조](../infra/tasks_pilot.tf#L116)

Cloud Run 리비전은 특정 Secret Manager 버전을 참조한다. `create_before_destroy`는 새 리소스를 먼저 생성하지만 이전 버전의 보존 기간을 보장하지 않는다. 키 교체로 이전 버전이 삭제되면 해당 버전을 참조하는 리비전으로 롤백할 때 새 인스턴스가 기동하지 못할 수 있다. 실제 배포로 검증하지 않았다.

- [ ] 롤백 기간에 이전 버전을 유지할지, 이전 이미지를 현재 유효한 시크릿 버전과 함께 다시 배포할지 결정한다. 테스트 환경에서 새 인스턴스 기동까지 확인한다.

참고 문서 — [Terraform 리소스 수명 주기](https://developer.hashicorp.com/terraform/language/meta-arguments/lifecycle#create_before_destroy) · [Cloud Run 시크릿 사용](https://docs.cloud.google.com/run/docs/configuring/services/secrets)

## 검증 범위

| 검증 | 이전 리뷰 결과 |
|---|---|
| 기존 Ginkgo 테스트 | Activity 46개, Gemini 114개, Fatigue 90개, Worker 선별 94개로 총 344개 통과 |
| 임시 Ginkgo 테스트 | `go test -overlay`로 문제 6건을 8개 사례에서 재현. 저장소에 포함하지 않음 |
| 정적 검사 | `go vet`, `git diff --check`, `terraform fmt -check` 통과 |
| DB 기반 통합 테스트 | 로컬 PostgreSQL 연결 권한 제한으로 미완료. 3번은 코드 경로만 확인 |

Gemini 응답은 모의 HTTP 응답으로 재현했다. 실제 영상에 대한 모델의 인식률이나 운영 환경의 장애 발생 빈도는 측정하지 않았다.
