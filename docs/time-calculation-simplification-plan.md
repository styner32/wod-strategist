# 운동 영상 시간 계산 단순화 계획

2026-12-14 · `sunjin/refactor-chunk-analysis` · 기준 커밋 `5e7fd53` · 제안 단계

**첫 PR은 진행률 계산에서 같은 청크를 두 번 검증하고 정렬하는 일을 없앤다.** 다음으로 WOD 시작점과 Pass 2에서 문자열을 반복해서 파싱하는 코드를 줄인다. 촬영 시간과 영상 시간을 변환할 때는 한 청크 안의 비례 계산만 공유한다. 어느 청크를 택할지, 빈 구간을 인정할지는 각 기능이 결정한다.

## 왜 같은 영상 10초가 서로 다른 시각이 되는가

10초 녹화하고 30초 멈춘 뒤 10초 더 녹화했다. 이 예에서는 각 청크의 촬영 길이와 영상 길이가 같다.

| 기준 | 첫 청크 | 두 번째 청크 | 사용처 |
|---|---:|---:|---|
| 촬영 시작부터 흐른 시간 | 0–10초 | 40–50초 | 모바일 청크의 `start_secs`, `end_secs`와 센서의 `*_ms` |
| 병합 영상에서의 위치 | 0–10초 | 10–20초 | `media_start_secs`, `media_end_secs`, 분석 구간, 재생 위치 |
| 일시정지를 뺀 녹화 타이머 | 0–10초 | 10–20초 | 모바일 `elapsedMs` 표시. 실제 영상 길이는 파일에서 따로 측정 |

- **영상 10초를 끝점으로 쓰면 촬영 10초, 시작점으로 쓰면 촬영 40초**다. 한 시각만 받는 역변환 함수는 어느 쪽인지 알 수 없다.
- WOD 전체가 영상 0–20초이고 두 끝점을 검증했다면 경과 시간은 50초다. 반면 일시정지를 가로지르는 단일 진행률 구간은 촬영 양 끝을 비우고 `recording_gap` 10–40초를 남긴다. 촬영 25초에는 이동할 영상이 없다.
- 서버 분할 청크의 `start_secs`는 원본 영상 기준일 수 있다. [저장 규칙](agent-memory/storage-and-session-format.md#capture-time-versus-media-time)에 따라 모바일 청크의 누락된 `media_*`를 촬영 시간으로 채우지 않는다.

## 먼저 고정할 회귀 사례

[workoutprogress.Build](../api/internal/workoutprogress/progress.go#L201)는 영상 식별자, 구간, 공백을 JSON으로 직렬화해 `source_version`을 만든다. [기록 집계](../api/internal/workoutprogress/benchmarks.go#L969)는 이 값이 다른 확정 기록을 재확인 대상(`needs_confirmation`)으로 분류한다. 같은 입력으로 재계산할 때 소수점 끝자리도 중요하다.

영상 0–10초가 촬영 0–10.2초에 대응할 때 휴식 구간 0–3초를 넣어 확인한 결과다. 예시의 `sourceID`는 `example`이고 `t`, `media`, `capture`는 각각 3, 10, 10.2를 저장한 `float64` 변수다.

| Go `float64` 연산 순서 | `capture_end_secs` | `source_version` 앞 12자리 |
|---|---:|---|
| 현재 방식 `(t / media) * capture` | `3.0599999999999996` | `a2bebe4ac236` |
| 비율을 먼저 계산한 `t * (capture / media)` | `3.06` | `626f5b316608` |

각 PR에서 같은 입력의 구간·공백 JSON, 순서, `source_version`을 **정확히** 비교한다. 첫 PR에서는 위 입력의 변경 전 해시 전체를 기대값으로 고정한다. 차이가 생기면 연산 순서, 반올림 시점, 정렬 순서부터 확인한다. 기존 결과를 바꾸려는 경우에는 별도 변경으로 분리한다.

## 구현 순서

### 1. 진행률 계산에서 청크 목록을 한 번만 준비

대상은 [workout_progress.go](../api/internal/worker/workout_progress.go#L57)와 [해당 테스트](../api/internal/worker/workout_progress_test.go#L345)다. 이 단계만 독립적으로 머지할 수 있다.

1. **테스트부터 추가한다.** 위의 두 사례와 입력 순서가 섞인 청크, 매핑 한쪽 누락, 분석 시작 전의 겹침을 Ginkgo로 고정한다. 기존 중단·충돌 테스트는 재사용한다.
2. `mapProgressCaptureTimes`와 `captureDiscontinuityPoints`에 반복된 필터와 정렬을 파일 안의 한 함수로 모은다. [activity.Timed와 MediaTimed](../api/internal/activity/summary.go#L110)를 모두 만족하는 행을 별도 슬라이스에 담고 기존 비교식으로 영상 시작 순서대로 정렬한다.
3. `buildWorkoutProgress`에서 청크 관측 보완에는 원본 목록을 넘긴다. 이후 준비한 목록 전체로 녹화 중단 지점을 구하고, 촬영 시각을 붙일 때만 분석 범위와 겹치는 행으로 좁힌다. 별도로 호출되는 `sessionCaptureDiscontinuities`도 같은 준비 함수를 거친다.
4. 이 단계에서 중복 행 제거, DB 조회 조건, 10ms 허용치, 보간 연산 순서는 그대로 둔다. **완료 기준은 진행률 생성 한 번에 검증·정렬 한 번, 기존 결과와 해시 일치**다.

### 2. WOD 시작점 계산에서 구간을 한 번만 파싱

[Segment](../api/internal/worker/video_analysis.go#L447)는 시작과 끝을 문자열로 보관한다. [parseSegmentTimestamp](../api/internal/worker/video_analysis.go#L1820)는 이미 공통이다. 문제는 실패를 0초로 바꾸는 `convertToSeconds` 호출이 워커 운영 코드 7개 파일에 48개 있고, [wod_evaluation.go](../api/internal/worker/wod_evaluation.go#L117)에만 14개 있다는 점이다.

- `Segment`는 기존 JSON·프롬프트 형식을 유지한다. 입력에서 시작과 끝을 한 번 읽어 영상 기준 초(`float64`)로 계산한다. 필요하면 원본 인덱스로 라벨과 표기만 참조한다. 문자열과 숫자를 각각 수정하는 캐시는 두지 않는다. 영상 요청에 필요한 `time.Duration`은 기존 `secondsDuration`으로 만든다.
- 검증된 구간을 정렬하고 최대 종료 시각, 후보 창, 포함 여부, 시작점 보정에 재사용한다. `startCoveredBySegment`의 정확한 포함 판정을 먼저 적용한다. 1초 이내 선행 보정은 AI에만 적용한다. 수동 지정은 공백 안에서도 가능하고 저장된 자동 시작점은 실제 구간 안에서만 재사용한다.
- [일반 분석](../api/internal/worker/video_analysis.go#L832)과 [재분석](../api/internal/worker/session_debug_reanalysis.go#L224)을 함께 확인한다. 지금은 탐색용 목록을 걸러 정렬하고, 실제 잘라내기는 호출자가 넘긴 목록에 수행한다. 두 목록을 합쳐 유효성 조건이나 순서를 바꾸지 않는다.
- **완료 기준**은 WOD 계산 내부 재파싱 0회다. 실제 0초와 해석 실패를 구분하고, 기존 시작점 상태·후보 조회 순서·잘라낸 결과를 유지한다. 기존 `filterSegments`의 영상 끝 +5초 허용은 AI 응답의 엄격한 상한과 분리한다.

### 3. Pass 2에서 AI에 보여 줄 범위와 결과로 채택할 범위를 숫자로 유지

[청크 묶기](../api/internal/worker/chunk_continuity.go#L192)에서 숫자를 문자열로 바꾼 뒤 [분할](../api/internal/worker/pass2_split.go#L261)과 [요청 준비](../api/internal/worker/video_analysis.go#L909)에서 다시 읽는다.

- 기존 `pass2Window`의 조회 구간을 채택 구간(`CoreStart`, `CoreEnd`)처럼 숫자로 표현한다. 프롬프트·캐시 키·외부 출력에서만 시간 문자열을 쓴다. [재분석 캐시 키](../api/internal/worker/session_debug_reanalysis.go#L324)에 구간 문자열과 프롬프트가 들어가므로 `00:30`을 `0:30`으로 바꿔도 재사용이 깨진다. 변경하지 않은 구간은 원래 표기를 보존한다.
- 현재 `formatSegmentTimestamp`를 거치는 값은 0.01초 단위로 반올림된다. 이 지점에서만 같은 숫자 반올림을 보존한다. 원래 정밀도를 유지하던 값이나 정수 초를 쓰는 `formatDuration`에 일괄 적용하지 않는다.
- [클립 상대 초 보정](../api/internal/worker/workout_progress_parse.go#L132)은 관측 응답을 읽을 때, [WOD 시작 기준으로 재배치](../api/internal/worker/wod_evaluation.go#L505)는 평가용 복사본을 만들 때만 한다.
- **완료 기준**은 분할 루프 안에서 문자열로 쓴 시간을 다시 읽는 곳이 0개이고, 기존 영상 요청 범위·채택 구간·반복 수·공백·재분석 캐시 키가 일치하는 것이다. 150초 분할 기준, 내부 경계 양쪽 5초 중첩, 휴식 구간으로 최대 5초 확장하는 조건을 각각 유지한다.

### 4. 촬영 시간과 영상 시간 사이의 변환식만 공유

[WOD 경과 시간](../api/internal/worker/wod_evaluation.go#L632), [심박수](../api/internal/worker/wod_evaluation.go#L685), [진행률](../api/internal/worker/workout_progress.go#L245)에서 청크를 선택한 뒤의 계산을 기존 [timeline.Chunk](../api/internal/timeline/timeline.go#L10)에 모은다. 초 단위로 `도착 시작 + (입력 - 출발 시작) / 출발 길이 * 도착 길이` 순서를 유지한다.

| 호출처 | 호출처가 계속 담당할 판단 |
|---|---|
| WOD 경과 시간 | 시작과 끝의 청크를 따로 고른다. 유효한 WOD 구간에서 촬영 양 끝을 검증할 수 없으면 영상 길이 차를 사용한다. |
| 심박수 | 출처를 확인하고 촬영 ms를 초로 한 번 변환한다. `[시작, 끝)`에 속하지 않는 표본은 건너뛴다. |
| 진행률 | 전체 구간의 연속성, 겹침, 누락, 중단 사유를 보존한다. 10ms 이내 경계 처리도 유지한다. |
| 센서 그래프 | [API](../api/internal/controllers/sensor_timeline_handlers.go#L61)가 검증한 ms 쌍으로 [웹](../web/src/history/timelineUtils.ts#L15)에서 변환한다. 마지막 끝점만 포함한다. |

기존 `SessionTimeline.CaptureToMedia`는 양 끝을 포함하고 촬영 시간순으로 검색한다. [sensor.MediaToCapture와 CaptureToMedia](../api/internal/sensor/media_mapping.go#L27)는 방향에 따라 비례식과 단순 오프셋을 쓴다. 두 구현 모두 현재 워커에서 호출하지 않는다. 그대로 교체하면 결과가 달라진다. 미사용 코드는 테스트 의도를 이관하고 참조를 재확인한 뒤 별도로 정리한다. `timeline → db → sensor` 의존성이 있어 `sensor`에서 `timeline`을 역으로 가져오지 않는다.

### 5. 앱과 웹에서 같은 판단을 반복하는 부분 정리

- [shared/workoutProgress.ts](../shared/workoutProgress.ts#L1261)의 `window`와 [휴식 확정](../shared/workoutProgress.ts#L1323)이 선택한 범위의 촬영 시각 검증만 공유한다. 허용되는 공백 사유, 단일 `set`의 기준 구간 확장 규칙은 유지한다. [Go selectedElapsed](../api/internal/workoutprogress/benchmarks.go#L719)와 같은 입력으로 허용·거부 결과를 대조한다.
- 웹은 [SessionDetailPage](../web/src/history/SessionDetailPage.tsx#L163)의 정렬 결과를 차트와 가이드에 전달한다. [재생 제어](../web/src/history/chunkPlayback.ts)는 50ms 허용치와 일시정지·탐색 중 가드를 유지한다.
- [모바일 녹화](../app/workout/visionTestPage.tsx#L660)는 화면 갱신·일시정지·종료에서 활성 시간 누적식만 공유한다. 청크 업로드와 재시도는 최초 산출한 촬영 범위를 유지한다. [Polar](../features/health/polar/polarSensorRecorder.ts#L145)는 이벤트 시각에서 기준 시각을 빼는 중복만 줄이고 BLE 종료 대기 전의 종료 시각을 보존한다.

## 동작을 바꾸는 수정은 별도 PR로 분리

1. **모바일 자막 동기화**를 먼저 검증한다. [buildCues](../features/wod/ui/WorkoutVideoPlayer.tsx#L68)는 촬영 시각과 플레이어 위치를 비교한다. 위 예시에서는 두 번째 자막이 40초부터라 20초짜리 병합 영상에 나오지 않는다. [모바일 응답 타입](../features/wod/api.ts#L206)에 [서버가 제공하는](../api/internal/db/db.go#L173) `media_start_secs`, `media_end_secs`를 반영하고, 병합본은 유효한 영상 범위가 있는 자막만 동기화하는 안을 권장한다. 미매핑 기록은 목록에서 보존한다. 파생 영상은 원본과 시간축이 일치하는지 별도 확인한다.
2. **피로도 계산**에서 [loadIntervals](../api/internal/fatigue/observation_load.go#L316)가 확정한 기록의 경과 시간을 합성 구간의 `End`에 넣고 `window`에서만 휴식을 차감한다. [기존 리뷰 4·5번](chunk-analysis-review-2026-12-14.md)의 중량만 확정한 사례와 운동 30초 뒤 휴식 30초 사례로 반복 수와 실제 운동 시간을 따로 검증한다. 기록 자체의 경과 시간은 유지한다.

세션 날짜와 시간대, 큐 예약·재시도 시각, FFmpeg 프레임 타임스탬프, DB·API 형식은 이번 범위에서 유지한다. 1ms 청크 인접성, 10ms 녹화 중단, 50ms 재생 오차는 목적이 달라 전역 상수 하나로 합치지 않는다.

## 변경 전후 확인표

| 입력 | 유지해야 할 결과 |
|---|---|
| 첫 후보 60–150초, 다음 후보 240–270초, 매번 대상 운동 없음 | 30–90 → 80–140 → 130–150 → 210–270초 순서로 최대 4회. 모호하면 즉시 `unresolved`로 종료하고 원래 세트를 유지 |
| 조회 범위 `[30,75)`, 응답 74.5초, 다음 운동 시작 75.2초 | 보정 후 조회 범위를 벗어나므로 확정하지 않음 |
| 경계에서 정확히 종료한 반복 1회, 경계를 넘는 지속 운동 | 반복은 `(시작, 끝]`에 한 번만 귀속. 지속 운동은 양쪽 구간과 겹친 길이만 집계 |
| 영상 10초, 촬영 15초인 구간을 `window` 또는 휴식으로 확정 | 전부 선택하면 15초, 일부만 선택하면 거부. 재생용 비례 보간을 사용하지 않음 |
| 촬영 양 끝 중 하나가 없거나 선택 범위에 상충하는 매핑 존재 | 누락을 0초로 대체하지 않음. 충돌한 범위에는 `unverified_capture_mapping` 유지 |

**기준 테스트 결과** — 기존 Go 283건(워커 선별 67건과 관련 5개 패키지 216건), Jest 8개 스위트 118건 통과. 별도 `go test -overlay` 임시 Ginkgo 5건으로 중단 경계, 공백, 해시 차이, 후보 창 순서, 보정 상한을 확인했다. 임시 파일은 저장소에 포함하지 않았다. DB 기반 WOD 통합 테스트, 실제 기기 재생, 라이브 AI 호출은 실행하지 않았다.

저장소 루트에서 아래 명령으로 기존 테스트를 다시 실행한다.

```sh
(cd api && go test ./internal/worker -count=1 -v -ginkgo.no-color -ginkgo.succinct \
  -ginkgo.focus='Pass 1 chunk continuity|Pass 2 continuous windows|trimWODSegments|decodeWODEvidenceList|Independent workout progress helpers|Workout progress continuity|Workout progress observation windows|convertToSeconds|formatSegmentTimestamp')
(cd api && go test -p 1 ./internal/timeline ./internal/activity ./internal/workoutprogress \
  ./internal/wodeval ./internal/fatigue -count=1 -v -ginkgo.no-color -ginkgo.succinct)
npm test -- --runInBand --watchman=false --silent --runTestsByPath \
  shared/workoutProgress.test.ts shared/workoutProgressRestSelection.test.ts \
  web/test/sensorTimeline.test.ts web/test/chunkPlayback.test.ts web/test/trackingBoxes.test.ts \
  features/wod/ui/WorkoutVideoPlayer.test.tsx features/wod/__tests__/captureWindow.test.ts \
  features/health/polar/__tests__/polarSensorRecorder.test.ts
```

2단계부터는 격리된 테스트 DB에서 `cd api && go test ./internal/worker -count=1 -ginkgo.focus='WOD full-session evaluation'`도 실행한다. 실제 기기에서는 녹화 중단 후 재개, 첫 자막과 재개 직후 자막, 녹화 종료 후 심박 그래프와 영상 위치를 함께 확인한다.
