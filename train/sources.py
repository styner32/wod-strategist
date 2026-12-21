"""Read existing FormBuddy records only. Credentials and signed URLs stay in memory."""
import hashlib
import json
import os
import re
import shutil
import socket
import subprocess
from datetime import datetime, timedelta, timezone
from http.client import HTTPException
from pathlib import Path
from urllib.error import HTTPError, URLError
from urllib.parse import urlencode, urlsplit
from urllib.request import HTTPRedirectHandler, Request, build_opener

ROOT = Path(__file__).resolve().parents[1]
RUNS = ROOT / "api/tmp/live-replay/runs"
KST = timezone(timedelta(hours=9))


class SourceError(Exception):
    """A safe-to-display reason, never a request, response body, or URL."""


def valid_id(sid, profile):
    if not isinstance(sid, str) or not re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9_-]{0,199}", sid):
        return False
    legacy = re.match(r"^P(\d+)-", sid)
    return not legacy or int(legacy[1]) == profile


def is_legacy_colon_id(sid, profile):
    if not isinstance(sid, str):
        return False
    match = re.fullmatch(r"(?:P(\d+)-)?[A-Za-z0-9]+-\d{4}-\d{2}-\d{2}-\d{2}:\d{2}", sid)
    return bool(match) and (not match[1] or int(match[1]) == profile)


def timestamp(value):
    # Go emits RFC3339Nano, while Python 3.9 only accepts 3 or 6 subsecond digits.
    value = re.sub(r"\.(\d+)(?=Z|[+-])", lambda m: "." + m[1][:6].ljust(6, "0"), value)
    return datetime.fromisoformat(value.replace("Z", "+00:00")).astimezone(KST)


def source_day(sid):
    match = re.search(r"-(\d{4})-?(\d{2})-?(\d{2})-", sid)
    try:
        return datetime(*map(int, match.groups()), tzinfo=KST) if match else None
    except ValueError:
        return None


def replays(profile, runs=RUNS):
    """Only the newest successful replay of each original recording."""
    seen = {}
    for report in runs.glob("*/report.json"):
        if not (report.parent / "merged.mp4").is_file():
            continue
        try:
            doc = json.loads(report.read_text())
            fixture = doc["fixture"]
            sid = fixture["source_session_id"]
            day = source_day(sid)
            run = doc["session_id"]
            if (doc["status"] != "passed" or fixture["source_profile_id"] != profile or not day
                    or not valid_id(sid, profile) or run != report.parent.name
                    or not valid_id(run, doc["profile_id"])):
                continue
            started = timestamp(doc["started_at"])
            if sid not in seen or started > seen[sid][0]:
                seen[sid] = (started, dict(session_id=sid, day=day.date().isoformat(),
                        title=title(fixture, sid), sort=day.timestamp(), source="replay", run=run))
        except (ValueError, KeyError, OSError, TypeError, AttributeError):
            continue
    return {sid: record for sid, (_, record) in seen.items()}


def title(row, sid):
    return ((row.get("wod_description") or "").strip() or sid).splitlines()[0][:90].strip('"')


def validate_sensor(path, sid, profile, digest=None):
    if not path.is_file():
        return None
    try:
        if digest and hashlib.sha256(path.read_bytes()).hexdigest() != digest:
            return None
        with path.open() as src:
            head = json.loads(src.readline())
        if (head["workout_session_id"] == sid and str(head["profile_id"]) == str(profile)
                and head.get("base_epoch_ms", 0) > 0):
            return path
    except (ValueError, KeyError, OSError, TypeError):
        pass
    return None


def replay_inputs(item, profile):
    folder = RUNS / item["run"]
    doc = json.loads((folder / "report.json").read_text())
    fixture = doc["fixture"]
    if (fixture["source_session_id"] != item["session_id"] or fixture["source_profile_id"] != profile
            or doc["session_id"] != item["run"] or doc["analysis"]["session_id"] != item["run"]):
        raise SourceError("재생 원본 식별자 불일치")
    sha = (doc.get("sensor_upload") or {}).get("sha256")
    sensor = validate_sensor(folder / "sensor.ndjson", item["run"], doc["profile_id"], sha) if sha else None
    return doc["analysis"].get("workout_progress"), doc["chunk_results"], folder / "merged.mp4", sensor


def settings():
    env = dict(os.environ)
    for path in (ROOT / "api/.env.live.local", ROOT / ".env", ROOT / "api/.env"):
        if path.is_file():
            for line in path.read_text().splitlines():
                key, _, value = line.partition("=")
                key = key.strip().removeprefix("export ")
                if key in ("LIVE_TEST_API_URL", "EXPO_PUBLIC_API_URL", "LIVE_TEST_USERNAME",
                           "LIVE_TEST_PASSWORD", "LIVE_TEST_JWT", "GCS_BUCKET_NAME"):
                    if not env.get(key):
                        env[key] = value.strip().strip("\"'")
    return env


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, *args):
        return None


class API:
    def __init__(self, profile):
        env = settings()
        self.profile = profile
        self.base = (env.get("LIVE_TEST_API_URL") or env.get("EXPO_PUBLIC_API_URL", "")).rstrip("/")
        base = urlsplit(self.base)
        if (base.scheme != "https" or not base.hostname or base.username or base.query or
                base.fragment or base.path != "/api/v1"):
            raise SourceError("HTTPS API 주소와 /api/v1 경로를 확인하세요.")
        self.bucket = env.get("GCS_BUCKET_NAME", "")
        self.opener = build_opener(NoRedirect)
        self.token = env.get("LIVE_TEST_JWT")
        if not self.token:
            if not env.get("LIVE_TEST_USERNAME") or not env.get("LIVE_TEST_PASSWORD"):
                raise SourceError("api/.env.live.local에 기존 로그인 정보가 필요합니다.")
            data = {"username": env["LIVE_TEST_USERNAME"], "password": env["LIVE_TEST_PASSWORD"]}
            self.token = self.request("/auth/login", login=data).get("token")
        if not self.token or not any(p["id"] == profile for p in self.request("/profiles")):
            raise SourceError("현재 로그인 계정에서 대상 프로필을 확인할 수 없습니다.")

    def request(self, path, *, login=None, optional=False, **params):
        headers = {"Content-Type": "application/json"}
        if self.token:
            headers["Authorization"] = "Bearer " + self.token
        data = json.dumps(login).encode() if login else None
        url = self.base + path + ("?" + urlencode(params) if params else "")
        try:
            with self.opener.open(Request(url, data=data, headers=headers), timeout=45) as response:
                return json.load(response)
        except HTTPError as exc:
            if optional and exc.code == 404:
                return None
            raise SourceError(f"FormBuddy API {path} 응답 {exc.code}") from None
        except URLError as exc:
            if isinstance(exc.reason, socket.gaierror):
                raise SourceError("FormBuddy API 호스트 이름 해석 실패 · DNS와 네트워크를 확인하세요.") from None
            raise SourceError(f"FormBuddy API {path} 연결 실패") from None
        except (OSError, HTTPException, ValueError):
            raise SourceError(f"FormBuddy API {path} 연결 또는 응답 오류") from None

    def history(self):
        result = {}
        skipped_legacy = 0
        for archived in ("false", "true"):
            query = dict(profile_id=self.profile, archived=archived, limit=100)
            while True:
                page = self.request("/history", **query)
                if not isinstance(page, list):
                    raise SourceError("목록 형식 불일치")
                for row in page:
                    if row.get("analysis_type") == "injury_supplement":
                        continue
                    sid = row["session_id"]
                    if row["profile_id"] != self.profile:
                        raise SourceError("기록의 프로필 또는 세션 ID 불일치")
                    if is_legacy_colon_id(sid, self.profile):
                        skipped_legacy += 1
                        continue
                    if not valid_id(sid, self.profile):
                        raise SourceError(f"기록의 프로필 또는 세션 ID 불일치 (record_id={row.get('id')})")
                    created = timestamp(row["created_at"])
                    day = timestamp(row["workout_at"]) if row.get("workout_at") else source_day(sid) or created
                    result.setdefault(sid, dict(session_id=sid, day=day.date().isoformat(), title=title(row, sid),
                                      sort=created.timestamp(), source="history", archived=archived == "true",
                                      updated=row.get("updated_at"), record_id=row["id"]))
                if len(page) < query["limit"]:
                    break
                cursor = min(row["id"] for row in page)
                if cursor <= 0 or cursor >= query.get("before_id", float("inf")):
                    raise SourceError("목록 페이지 순서 불일치")
                query["before_id"] = cursor
        if skipped_legacy:
            print(f"구형 콜론(:) 세션 ID {skipped_legacy}건 건너뜀")
        return result

    def analysis(self, sid):
        data = self.request(f"/sessions/{sid}/analysis", profile_id=self.profile)
        row = data.get("analysis") or {}
        if (data["session_id"] != sid or row.get("profile_id") != self.profile
                or row.get("session_id") != sid):
            raise SourceError("분석 결과와 원본의 소유 정보가 다릅니다.")
        progress = row.get("workout_progress")
        if not progress and row.get("status") == "COMPLETED":
            other = self.request(f"/sessions/{sid}/workout-progress", profile_id=self.profile, optional=True)
            progress = (other or {}).get("progress")
        summary = row.get("sensor_summary") or {}
        sensor = {"state": row.get("sensor_state"), "version": row.get("sensor_version"),
                  "request_id": summary.get("request_id"), "summary_version": summary.get("version"),
                  "generation": summary.get("source_generation")}
        return progress, data.get("chunks") or [], sensor

    def confirmations(self, sid, progress):
        """Fetch active confirmed performance records matching the current progress source_version."""
        if not isinstance(progress, dict):
            return []
        data = self.request(f"/sessions/{sid}/workout-progress", profile_id=self.profile, optional=True)
        if not isinstance(data, dict):
            return []
        source_version = (progress.get("source_version") or "").strip()
        out = []
        for rec in data.get("records") or []:
            if not isinstance(rec, dict) or rec.get("status") != "confirmed":
                continue
            if source_version and (rec.get("source_version") or "").strip() != source_version:
                continue
            out.append(rec)
        return out

    def video(self, sid, path=None):
        for kind in ("merged", "encoded"):
            data = self.request(f"/video-download/{sid}", profile_id=self.profile, kind=kind, optional=True)
            if data is not None:
                break
        if not data or data["session_id"] != sid or data["kind"] != kind:
            raise SourceError("병합 영상 또는 인코딩 영상 없음")
        url = data["download_url"]
        u = urlsplit(url)
        if (u.scheme != "https" or not u.hostname or u.username or
                not (u.hostname == "storage.googleapis.com" or u.hostname.endswith(".storage.googleapis.com"))):
            raise SourceError("저장소 주소 확인 필요")
        # No API Authorization header on signed storage requests.
        try:
            if path is None:
                request = Request(url, headers={"Range": "bytes=0-0"})
                with self.opener.open(request, timeout=15) as resp:
                    if not resp.read(1):
                        raise SourceError("저장된 영상이 비어 있습니다.")
                return kind
            with self.opener.open(url, timeout=90) as resp, path.open("xb") as target:
                size = int(resp.headers.get("Content-Length", 0))
                if size + 1024**3 > shutil.disk_usage(path.parent).free:
                    raise SourceError("디스크 여유 공간 부족")
                shutil.copyfileobj(resp, target, 1024**2)
                if size and target.tell() != size:
                    raise SourceError("영상 다운로드 중단")
        except (OSError, HTTPException):
            raise SourceError("저장소 영상 다운로드 실패") from None
        return kind

    def sensor(self, sid, ref, path=None):
        """Check or fetch only the owned session's raw object. Never list the bucket."""
        if not shutil.which("gsutil") or not re.fullmatch(r"[\w.-]+", self.bucket):
            raise SourceError("gsutil 설치와 GCS_BUCKET_NAME 설정을 확인하세요.")
        info = self.request(f"/sessions/{sid}/sensor-status", profile_id=self.profile)
        version, uid = str(info.get("version")), info.get("request_id") or ""
        if (not valid_id(sid, self.profile) or ref["state"] != "COMPLETED" or info.get("state") != "COMPLETED"
                or not re.fullmatch("[1-9][0-9]*", version)
                or not re.fullmatch(r"(?i)[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}", uid)
                or any(v is not None and str(v) != version for v in (ref["version"], ref["summary_version"]))
                or ref["request_id"] not in (None, uid)):
            raise SourceError("센서 상태 또는 원본 버전 불일치")
        obj = f"gs://{self.bucket}/videos/{self.profile}/{sid}/sensor_telemetry_v{version}_{uid}.ndjson"
        if ref["generation"] is not None:
            if not re.fullmatch(r"[1-9][0-9]*", str(ref["generation"])):
                raise SourceError("센서 원본 세대 번호 오류")
            obj += "#" + str(ref["generation"])
        action = ["stat", obj] if path is None else ["cp", obj, str(path)]
        try:
            subprocess.run(["gsutil", "-q", *action], check=True, stdin=subprocess.DEVNULL,
                           timeout=90, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        except (subprocess.SubprocessError, OSError):
            raise SourceError("GCS 센서 접근 실패 · 계정 권한, 네트워크, 파일 존재 여부를 확인하세요.") from None
        if path is not None and not validate_sensor(path, sid, self.profile):
            raise SourceError("가속도 파일의 세션 또는 프로필 불일치")
        return path
