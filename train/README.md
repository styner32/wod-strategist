# FormBuddy 운동 기록을 Mac에서 검수하고 학습하기

저장된 분석에서 한 번의 반복이 끝난 구간을 찾아 무음 MP4와 숫자 특징으로 변환한다. 앱의 분석 결과와 원본 파일은 변경하지 않는다. 프로젝트 루트에서 실행한다.

## 필요한 데이터

| 항목 | 가져오는 곳 | 사용 목적 |
|---|---|---|
| 원본 세션 ID, 업로드 시각, 운동일 | FormBuddy `GET /history`의 일반·보관 목록 | 중복 제거, 최신순 처리, 운동일별 평가 분리 |
| 동작명, 반복 시작·종료 초, 완료 여부 | `GET /sessions/{sid}/analysis`의 `analysis.workout_progress.intervals[].rep_events` | 영상에서 1회 반복을 자르는 기준과 검수 전 라벨 |
| 병합 MP4 | `GET /video-download/{sid}?profile_id=…&kind=merged`가 발급한 GCS 서명 URL | 720p CFR 30fps 무음 클립(`±1.5s` 패딩, 연속 `bout`은 `±2.0s` 패딩)과 핵심 구간 움직임 분포 8개 |
| 촬영 시각과 영상 시각의 대응 | 세션 분석의 `chunks`에 있는 `start_secs`, `end_secs`, `media_start_secs`, `media_end_secs` | 센서 시각 변환 및 녹화 일시정지(`pause`) 경계 클램핑 |
| 추적 박스 앵커 (선택) | 세션 분석 `chunks`의 `target_cues.boxes` (`!ambiguous`, `confidence >= 0.7`) | `tracking.json`에 `media` 시각 기준 정규화 좌표(`[ymin, xmin, ymax, xmax]`, 0–1000) 저장 |
| 웹 확정 기록 (선택) | `GET /sessions/{sid}/workout-progress`의 현재 `source_version` 일치 `confirmed` `records` | `confirmation_status` 대조 배지 및 확정 `Rest` 구간 추출 |
| H10 3축 가속도 원본 (선택) | `sensor-status`와 분석의 `sensor_summary`를 대조한 뒤 GCS에서 NDJSON 읽기 | 핵심 구간 요약 7개(`acc_x..sd_norm`) + 클립/구간별 50Hz 원시 시계열 `acc/*.json`, `bouts/*_acc.json` |
| 채택, 제외, 보류 | 로컬 검수 화면에서 저장한 파일 | 검수 모델에는 채택한 구간만 사용 |

원본 영상과 반복 시각이 있으면 영상 모델부터 학습할 수 있다. 심박수, 신체 프로필, 코칭 문장, 전체 DB 덤프, AI API 키는 학습 입력에 쓰지 않는다. 센서 원본에 심박수도 포함될 수 있으나 가속도 특징만 계산하고 임시 다운로드를 정리한다.

## 연결 확인

```bash
python3 train/run.py check --limit 3
```

로컬 도구와 버킷 설정을 표시하고, 기존 계정으로 로그인해 이력 수와 최근 세션의 반복 후보 수를 확인한다. 영상은 첫 1바이트만 요청한다. 센서 처리가 완료된 경우 시간 매핑과 GCS 객체 메타데이터 접근을 확인한다. 파일 전체의 무결성과 실제 가속도 표본은 `sync`에서 확인한다. 점검은 학습 데이터를 쓰지 않는다. 이력의 동작 경계는 API가 제공하므로 GCS 파일 목록만으로 학습 표본을 복구할 수 없는 경우가 있다.

## 매일 쓰는 명령

```bash
# 가장 최근에 올린 미처리 운동 한 건
python3 train/run.py sync --limit 1
open train/data/1/review.html
```

전체 이력을 차례로 받으려면 `--limit 1`을 빼고 실행한다. 처리 중에는 `Ctrl+C`로 중단할 수 있다. 완료된 운동은 보존하고 중단한 운동부터 다시 처리한다. 처리 또는 가져오기 명령을 동시에 실행하지 않는다.

1. 검수 화면에서 가장 최근의 대기 구간이 먼저 열린다. 재생 위치는 각 분석에 쓰인 영상의 초 단위다. 일부 로컬 재생본은 원본의 일부만 사용한다.
2. 본인이 해당 동작을 온전히 한 번 수행하면 **A**로 채택한다. 다른 사람, 다른 동작, 잘린 반복이나 두 번 이상 수행한 구간은 **X**로 제외한다. 불명확하면 **P**로 보류한다.
3. **전체 판정 저장**을 누른다. 브라우저가 내려받은 파일을 아래 명령으로 반영한다. 중복 다운로드됐다면 최신 파일의 실제 경로를 따옴표로 감싼다. 예를 들어 `"$HOME/Downloads/motion-decisions (1).json"`으로 지정한다.
4. `import`가 판정을 병합하고 채택한 구간만으로 전체 모델을 다시 학습한다. 중간에 쉬거나 창을 닫기 전에도 **전체 판정 저장** → `import`로 저장할 수 있다(`pending` 구간은 충돌 없이 덮어쓰며, 다시 열면 남은 대기 구간부터 이어진다). 가져오기가 끝나면 검수 화면을 다시 연다.

```bash
python3 train/run.py import ~/Downloads/motion-decisions.json
python3 train/run.py status
python3 train/run.py predict
```

판정은 로그아웃이나 서버 연결 여부와 무관하게 로컬에 남는다. 기존 채택 또는 제외 판정과 충돌하는 파일은 거절된다. 의도적으로 판정을 고쳤을 때만 최신 파일을 확인하고 `import` 끝에 `--replace`를 추가한다. 파일에 없는 ID의 기존 판정은 유지된다.

## 처음 설정할 때

- macOS, Python 3.12(`train/.python-version` 고정, Step 1 스크립트는 3.9+ 표준 라이브러리 호환), `ffmpeg`, `ffprobe`가 필요하다.
- Step 2+ ML·포즈 환경은 `uv`와 `train/pyproject.toml`로 관리하며, 모든 선택 패키지는 상업적 이용이 가능한 라이선스(Apache 2.0 / MIT / BSD)만 사용한다(`ultralytics` 등 AGPL 금지).
  ```bash
  uv sync --directory train --extra ml --extra pose
  train/.venv/bin/python train/run.py status
  ```
  - 필요 시 `--extra mediapipe` 또는 `--extra detr`(`rfdetr`, Step 3 기구 탐지기)를 추가로 설치할 수 있다. `train/.venv/`는 `.gitignore`로 Git에서 제외된다.
- 기본 프로필은 1이다. 다른 소유 프로필로 작업할 때는 모든 하위 명령 앞에 `--profile 번호`를 붙인다. 실험용 재생 프로필 10은 제외한다.
- 서버 목록은 현재 프로젝트의 HTTPS API와 기존 계정을 사용한다. `api/.env.live.local`의 `LIVE_TEST_JWT` 또는 `LIVE_TEST_USERNAME`, `LIVE_TEST_PASSWORD`를 이용한다. `LIVE_TEST_API_URL`이 비어 있으면 루트 `.env`의 `EXPO_PUBLIC_API_URL`을 쓴다. 프로필 접근 권한을 확인한다.
- 가속도 원본이 있는 경우에만 `gsutil`과 `GCS_BUCKET_NAME`에 대한 읽기 권한이 필요하다. 접근하지 못하면 영상부터 처리한다. 권한을 복구한 후 `sync --retry`로 해당 센서만 보완할 수 있다. 클라우드 저장소 조회와 다운로드에 비용이 발생할 수 있다. 유료 AI 재분석은 실행하지 않는다.
- 검수 화면은 정적 로컬 파일이다. 영상과 검수 결과를 외부로 전송하지 않는다. 로그인과 원본 조회는 `check`와 온라인 `sync`에서만 수행한다. 로컬 재생 기록만 사용하려면 `sync --offline`을 실행한다.

## 결과 읽기

| 명령 | 동작 |
|---|---|
| `sync` | 소유 프로필의 일반·보관 이력과 기존 로컬 재생본을 원본 세션 ID로 통합한다. 서버는 생성 시각 내림차순, 재생본은 원래 운동일 기준이다. v2부터 `tracking.json`, `bouts.json`, `acc/*.json`, 휴식(`Rest`) 샘플 클립, `manifest.jsonl`을 함께 만든다. |
| `sync --no-bouts` | 연속 구간(`bouts/*.mp4`) 클립 추출을 생략한다. |
| `sync --session SID` | 지정한 `session_id`만 우선 수집한다(여러 번 지정 가능). `recommend` 출력 명령과 함께 사용한다. |
| `sync --upgrade-v2` | 기존 v1 `ready` 세션을 `video_sha256`과 기존 채택/제외 판정 ID가 모두 유지되는지 검증한 뒤 v2로 안전하게 재추출한다. |
| `recommend [--limit N]` | 읽기 전용·표준 라이브러리로 미수집(`queued`) 세션을 분석해 단일일(`1일차`) 동작의 교차검증 확보와 누락 핵심 동작 보강에 유리한 세션을 우선 추천한다. |
| `sync --retry` | 반복 시각이 없던 기록과 센서 다운로드가 실패한 기록(50Hz `acc/*.json`·`bouts/*_acc.json` 포함)을 다시 확인한다. |
| `status [--all]` | 기록별 준비·학습 상태(`학습완료`, `미학습(재학습필요)`, `판정변경(재학습필요)`, `일부학습(대기 N)`, `검수대기(대기 N)`, `재학습필요(이력미기록)` 등)와 제외 사유를 표시하고 CSV·매니페스트·검수 화면을 갱신한다. 기본은 `ready`/`failed`/`skipped` 전체와 `queued` 상위 5건만 요약하고, `--all`로 전체 `queued` 목록을 출력한다. |
| `train` | 채택한 구간만으로 전체 재학습하고, `reviewed.json`에 `eval_holdout_day`, `trained_sample_ids`, `trained_sessions`를 기록한다. 유효 동작이 두 종류 미만이면 기존 모델을 유지한다. |
| `train --preview` | 보류 및 미검수까지 포함한 예비 모델을 따로 만든다. 제외한 구간은 쓰지 않는다. |
| `pose` | `train/.venv/bin/python train/run.py pose`로 실행. `tracking.json` 앵커와 Apache 2.0 `YOLOX`+`ByteTrack`+`RTMPose`(17관절)로 타인을 제거한 본인 관절 시계열(`poses/*.npz`)과 세션당 ~5%(최대 5개) QA 프리뷰(`qa_previews/*.mp4`)를 생성한다. (`--session`, `--limit`, `--include-bouts`, `--fast`, `--frame-stride`, `--det-stride`, `--qa-per-session`, `--mode`, `--device`, `--mask-bystanders`, `--force`) |
| `train-temporal` | `poses/*.npz` + 50Hz `acc/*.json` (`Rest` 포함)으로 PyTorch MPS 듀얼 스트림 1D-TCN 모델을 학습하고, 날짜별 Holdout · 교차 날짜 GroupKFold 평가 및 ONNX(`temporal_reviewed.onnx`) 내보내기를 수행한다. (`--preview`, `--epochs`, `--batch-size`, `--lr`, `--device`, `--min-class-samples`, `--min-coverage`, `--no-onnx`) |
| `predict-temporal [샘플 ID]` | 저장된 시계열 모델(`.pt` 또는 `--use-onnx`)로 한 구간의 Top-K 예측과 센서 사용 여부를 표시한다. |
| `train-counter` | `pose --include-bouts`로 추출한 연속 구간(`poses/bouts/*.npz`) + 50Hz `bouts/*_acc.json`으로 동작/휴식 프레임 분할 및 자동 Rep 카운터(1D-TCN)를 학습·평가하고 가변 길이 ONNX(`counter_{mode}.onnx`)를 내보낸다. (`--preview`, `--epochs`, `--batch-size`, `--lr`, `--device`, `--min-class-samples`, `--min-coverage`, `--no-onnx`) |
| `count-bout` | 저장된 연속 카운터 모델(`.pt` 또는 `--use-onnx`)로 세션(`--session`) 또는 구간(`--bout`)의 동작 구간·예측 Rep 수·밀도 합을 기준값과 비교 출력한다. (`--preview`) |
| `shadow-eval` | API 호출·데이터 변경 없이(`--session`, `--preview`, `--use-onnx`, `--out`) 로컬 TCN·카운터를 Gemini 후보·웹 확정·검수 정답과 오프라인 비교하고 신뢰도 임계값(`0.70..0.95`) 캘리브레이션 표를 출력한다. |
| `predict [샘플 ID]` | 저장된 검수 모델로 한 구간을 예측하고 `[이미 학습에 사용됨]` / `[미학습 샘플]` 여부를 함께 표시한다. 기본값은 대기 구간 → 미학습 구간 → 첫 구간 순이다. |

`queued`는 처리 대기, `ready`는 검수 가능한 영상 준비 완료, `skipped`는 완전한 반복 구간 없음, `failed`는 조회나 변환 실패를 의미한다. 서버 조회가 실패하면 로컬 자료는 유지되고 종료 코드는 1이다. 실패한 운동은 다음 실행에서 재시도한다. 한 건씩 처리할 때에는 아직 시도하지 않은 운동을 실패한 운동보다 우선한다. `ready`인 운동은 이후 서버에서 수정되더라도 기존 영상과 판정이 유지된다.

아주 오래된 이력처럼 분석에 개별 반복 시각이 없으면 샘플을 만들지 않는다. 이력 API에 올라오지 않은 영상 파일도 목록에 포함되지 않는다. 화면 전체 움직임과 가슴 가속도는 각각 별도 모델로 학습한다. 새 동작이나 휴식을 자동으로 거르지 못한다. 자동 횟수 측정이나 자세의 정확성을 평가하는 모델은 아니다.

평가에는 최신 운동일 전체를 남겨둔다. 그날과 이전 날짜에 공통으로 나온 동작이 두 종류 이상일 때에만 이전 날짜에서 배운 동작의 일치율을 계산한다. 그 후 전체 유효 샘플로 저장용 모델을 학습한다. 학습에 이미 쓴 구간을 예측한 결과는 정확도 근거가 되지 않는다.

## 다른 스레드와 데이터 공유

같은 체크아웃을 쓰는 스레드는 `python3 train/run.py status`로 이어서 작업한다. 별도 worktree에서는 기존 체크아웃의 `train/run.py`를 절대 경로로 실행하면 그 체크아웃의 설정과 데이터를 사용한다. 새 체크아웃으로 Git 파일만 가져오면 개인 데이터는 따라오지 않는다. 한 프로필의 작업이 실행 중이면 같은 프로필에 쓰는 다른 명령은 중단된다.

저장소의 `.gitignore`와 사전 커밋 훅이 `train/data/`와 `motion-decisions*.json`을 보호한다. 새 클론에서는 `make install-hooks`로 훅을 활성화한다. 경로 기준 보호이므로 내보낸 JSON, 영상, 센서 원본을 소스 파일 옆에 두지 않는다.

## 보관과 테스트

`train/data/<프로필 번호>/`에 `catalog.json`, `decisions.json`, `relabels.json`, `sessions/<sid>/{clips/,acc/,bouts/,poses/,rows.json,tracking.json,bouts.json,pose_index.json,source.json}`, `qa_previews/`, `features.csv`, `manifest.jsonl`, `review.html`, `models/reviewed.json`과 예비 모델이 저장된다. 녹화본 전체와 원시 센서 다운로드는 임시로만 쓰고 720p CFR 30fps 무음 클립, 50Hz 구간 가속도 시계열, 타인 제거 관절 시계열(`.npz`), QA 프리뷰만 남긴다. 검수 화면(`review.html`)은 기본 `1배` 재생(`0.25/0.5/1/1.5/2배`), `B` 키 추적 박스 오버레이, 오분류 동작 교정(`relabels.json`), 다수 세션/학습상태/동작/경고/`AI 예측 불일치·저신뢰` 필터, TCN 예측 캐시(`models/temporal_predictions.json`) 배지 및 예측값 원클릭 교정, 경고·불일치 제외 기본 옵션과 1단계 되돌리기를 갖춘 일괄 채택을 지원한다. 이 폴더는 Git에서 제외되며 다른 사람의 모습도 담길 수 있다. **작업 폴더를 정리하거나 다른 Mac으로 옮기기 전에 프로필 폴더 전체를 비공개 위치에 백업한다.**

```bash
python3 -B -m unittest discover -s train -v
```

## 자동저장 검수 스튜디오 (Go + TypeScript)

정적 `review.html` 대신 브라우저에서 판정과 종목 교정을 `decisions.json` · `relabels.json`에 즉시 자동 저장하는 로컬 스튜디오도 사용할 수 있다. Go 백엔드(`train/server/`, 무의존 표준 라이브러리)가 `train/run.py`와 `decisions.json`·`relabels.json` 보호용 `.decisions.lock`만 공유하므로, `pose`/`sync`/`train-temporal`/`train-counter` 등 파이프라인(`.lock`)이 도는 동안에도 스튜디오에 접속해 계속 검수·자동 저장할 수 있다(`import` 순간에만 잠깐 `423 Locked`).

```bash
# 1회 UI 빌드 (이후 변경 시에만 다시 실행)
npm --prefix train/ui install
npm --prefix train/ui run build

# 로컬 스튜디오 서버 실행 (기본 127.0.0.1:8787, 프로필 1)
go -C train/server run .
```

- 개발 모드: 터미널 1에서 `go -C train/server run .`, 터미널 2에서 `npm --prefix train/ui run dev` (`http://127.0.0.1:5174`, `/api`·`/media` 자동 프록시).
- 진행 중인 정적 `review.html` 내보내기 파일(`motion-decisions.json`)은 상단 **판정 JSON 가져오기**로 그대로 병합할 수 있으며(충돌 시 확인), **JSON 백업**으로 언제든 내려받을 수 있다.
- 테스트: `go -C train/server test -race -v ./...` 및 `npm --prefix train/ui test`.
