#!/usr/bin/env python3
"""Local FormBuddy sample queue. See README.md in this directory."""
import argparse
import ast
import csv
import fcntl
import hashlib
import io
import json
import math
import os
import shutil
import struct
import subprocess
import sys
import tempfile
import zipfile
from collections import Counter
from contextlib import contextmanager
from pathlib import Path
import time

if __name__ == "__main__":
    sys.dont_write_bytecode = True

import features
import learn
import sources
from sources import SourceError

HERE = Path(__file__).resolve().parent
DATA = sources.ROOT / "train/data"
STATUS_QUEUED_PREVIEW = 5
TEMPORAL_FEATURE_VERSION = 2
TEMPORAL_POSE_CHANNELS = 87
TEMPORAL_ACC_CHANNELS = 5
COUNTER_FEATURE_VERSION = 2
COUNTER_POSE_CHANNELS = 86
COUNTER_ACC_CHANNELS = 6


def _is_compatible_temporal_meta(meta):
    """Return True when saved temporal metadata matches the current feature schema."""
    if not isinstance(meta, dict):
        return False
    cfg = meta.get("config") if isinstance(meta.get("config"), dict) else {}
    return (
        meta.get("feature_version") == TEMPORAL_FEATURE_VERSION
        and cfg.get("preprocess_version") == TEMPORAL_FEATURE_VERSION
        and cfg.get("pose_channels") == TEMPORAL_POSE_CHANNELS
        and cfg.get("acc_channels") == TEMPORAL_ACC_CHANNELS
    )


def _is_compatible_counter_meta(meta):
    """Return True when saved counter metadata matches schema and canonical Rest contract."""
    if not isinstance(meta, dict):
        return False
    cfg = meta.get("config") if isinstance(meta.get("config"), dict) else {}
    classes = meta.get("classes")
    if not isinstance(classes, list) or len(classes) < 2 or classes[0] != "Rest":
        return False
    if any(not isinstance(c, str) or not c.strip() or c.strip().casefold() in ("rest", "휴식") for c in classes[1:]):
        return False
    canon = [_canonical_movement(c) for c in classes]
    if len(set(canon)) != len(canon):
        return False
    return (
        meta.get("feature_version") == COUNTER_FEATURE_VERSION
        and cfg.get("preprocess_version") == COUNTER_FEATURE_VERSION
        and cfg.get("pose_channels") == COUNTER_POSE_CHANNELS
        and cfg.get("acc_channels") == COUNTER_ACC_CHANNELS
    )


def _has_model_onnx(models_dir, prefix, mode, meta):
    """Pure-stdlib check mirroring temporal/counter _resolve_onnx_path."""
    if not isinstance(meta, dict):
        return False
    artifacts = meta.get("artifacts") if isinstance(meta.get("artifacts"), dict) else None
    if artifacts is not None and "onnx" in artifacts:
        name = str(artifacts.get("onnx") or "").strip()
        if not name:
            return False
        return (models_dir / name).is_file()
    return (models_dir / f"{prefix}_{mode}.onnx").is_file()


def _parse_npy_1d(raw):
    """Parse a small C-order numeric/bool .npy buffer using only stdlib."""
    if len(raw) < 10 or raw[:6] != b"\x93NUMPY":
        return None
    major = raw[6]
    if major == 1:
        hlen = struct.unpack_from("<H", raw, 8)[0]
        off = 10
    elif major in (2, 3):
        if len(raw) < 12:
            return None
        hlen = struct.unpack_from("<I", raw, 8)[0]
        off = 12
    else:
        return None
    if len(raw) < off + hlen:
        return None
    header = ast.literal_eval(raw[off:off + hlen].decode("latin1"))
    if header.get("fortran_order"):
        return None
    shape = header.get("shape") or ()
    descr = str(header.get("descr") or "")
    fmt_map = {
        "<f4": ("<f", 4),
        "<f8": ("<d", 8),
        ">f4": (">f", 4),
        ">f8": (">d", 8),
        "|b1": ("?", 1),
        "<b1": ("?", 1),
        "|u1": ("B", 1),
        "<i4": ("<i", 4),
        "<i8": ("<q", 8),
    }
    spec = fmt_map.get(descr)
    if spec is None:
        return None
    ch, width = spec
    count = 1
    for dim in shape:
        count *= int(dim)
    payload = raw[off + hlen:off + hlen + count * width]
    if len(payload) < count * width:
        return None
    vals = struct.unpack(f"{ch[0]}{count}{ch[1:]}" if len(ch) == 2 else f"{count}{ch}", payload)
    return list(vals)


def _canonical_movement(label):
    cleaned = str(label or "").strip()
    return "Rest" if cleaned.casefold() in ("rest", "휴식") else cleaned


def _is_valid_temporal_cv_eval(cv):
    return (
        isinstance(cv, dict)
        and cv.get("evaluated") is True
        and isinstance(cv.get("exercise_scored"), int)
        and not isinstance(cv.get("exercise_scored"), bool)
        and cv["exercise_scored"] > 0
    )


def _npz_core_stats(pose_path, row):
    """Compute (core_frames, core_coverage) on [core_start, core_end) without numpy."""
    try:
        with zipfile.ZipFile(pose_path, "r") as zf:
            names = set(zf.namelist())
            if "frame_times.npy" not in names or "target_present.npy" not in names:
                return None
            frame_times = _parse_npy_1d(zf.read("frame_times.npy"))
            present = _parse_npy_1d(zf.read("target_present.npy"))
            if not frame_times or not present or len(frame_times) != len(present):
                return None
            cs_vals = _parse_npy_1d(zf.read("core_offset_start.npy")) if "core_offset_start.npy" in names else None
            ce_vals = _parse_npy_1d(zf.read("core_offset_end.npy")) if "core_offset_end.npy" in names else None
    except (OSError, zipfile.BadZipFile, ValueError, SyntaxError, struct.error):
        return None

    core_start = float(cs_vals[0]) if cs_vals else float(row.get("core_offset_start", 0.0))
    core_end = float(ce_vals[0]) if ce_vals else float(row.get("core_offset_end", row.get("seconds", 0.0)))
    clip_dur = float(frame_times[-1])
    if core_end > core_start:
        if core_start > clip_dur + 1e-6:
            return 0, 0.0
        idxs = [i for i, t in enumerate(frame_times) if core_start - 1e-6 <= t < core_end - 1e-6]
        if not idxs:
            idxs = [i for i, t in enumerate(frame_times) if core_start - 1e-6 <= t <= core_end + 1e-6]
        if not idxs:
            return 0, 0.0
        if len(frame_times) >= 2:
            diffs = sorted(float(frame_times[i] - frame_times[i - 1]) for i in range(1, len(frame_times)))
            dt = diffs[len(diffs) // 2]
            if not math.isfinite(dt) or dt <= 0.0:
                dt = 1.0 / 30.0
        else:
            dt = 1.0 / 30.0
        dt = max(1.0 / 60.0, min(dt, 0.25))
        tol = max(0.15, 2.5 * dt)
        first_t = float(frame_times[idxs[0]])
        last_t = float(frame_times[idxs[-1]])
        lead_gap = max(0.0, first_t - core_start)
        trail_gap = max(0.0, core_end - (last_t + dt))
        decoded_span = max(0.0, min(core_end, last_t + dt) - max(core_start, first_t))
        if (lead_gap > tol or trail_gap > tol) and decoded_span < 0.70 * (core_end - core_start):
            return 0, 0.0
    else:
        idxs = list(range(len(frame_times)))
    cov = sum(1 for i in idxs if present[i]) / len(idxs)
    return len(idxs), cov
FIELDS = [
    "id", "session_id", "day", "movement", "decision", "start_sec", "end_sec", "seconds",
    "clip", "black_frames_10fps", *learn.FEATURES["video"], *features.ACC,
    "sample_kind", "clip_start_sec", "clip_end_sec", "core_offset_start", "core_offset_end",
    "clip_fps", "acc_file", "confirmation_status", "tracking_boxes", "bout_id", "rest_source",
]


def read(path):
    return json.loads(path.read_text(encoding="utf-8")) if path.exists() else {}


def write(path, payload):
    if not isinstance(payload, str):
        payload = json.dumps(payload, ensure_ascii=False, allow_nan=False, indent=2)
    with tempfile.NamedTemporaryFile("w", encoding="utf-8", dir=path.parent, delete=False) as f:
        f.write(payload)
    Path(f.name).replace(path)


@contextmanager
def _decisions_lock(data, timeout=2.0):
    lock_path = data / ".decisions.lock"
    lock_path.parent.mkdir(parents=True, exist_ok=True)
    with lock_path.open("a") as lock:
        deadline = time.monotonic() + float(timeout)
        while True:
            try:
                fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
                break
            except BlockingIOError:
                if time.monotonic() >= deadline:
                    raise SourceError("검수 저장 잠금 대기 시간 초과 · 잠시 후 다시 시도하세요.") from None
                time.sleep(0.025)
        try:
            yield
        finally:
            fcntl.flock(lock, fcntl.LOCK_UN)


def ordered(catalog):
    return sorted(catalog.values(), key=lambda x: (x["sort"], x.get("record_id", 0), x["session_id"]), reverse=True)


def _cmd_prefix(profile):
    py = "train/.venv/bin/python" if (HERE / ".venv/bin/python").is_file() else "python3"
    prof = f" --profile {profile}" if profile != 1 else ""
    return f"{py} train/run.py{prof}"


def _load_pose_index(data, catalog):
    pose_by_id = {}
    for item in catalog.values():
        if item.get("status") != "ready":
            continue
        path = data / "sessions" / item["session_id"] / "pose_index.json"
        if path.is_file():
            doc = read(path)
            clips = doc.get("clips") if isinstance(doc, dict) else None
            if isinstance(clips, dict):
                pose_by_id.update(clips)
    return pose_by_id


def _load_bout_pose_index(data, catalog):
    bouts_by_sid = {}
    for item in catalog.values():
        if item.get("status") != "ready":
            continue
        sid = item["session_id"]
        path = data / "sessions" / sid / "pose_index.json"
        if path.is_file():
            doc = read(path)
            bouts = doc.get("bouts") if isinstance(doc, dict) else None
            if isinstance(bouts, dict) and bouts:
                bouts_by_sid[sid] = bouts
    return bouts_by_sid


def _file_sig(path):
    if path is None or not path.is_file():
        return [False, 0, 0]
    st = path.stat()
    return [True, st.st_mtime_ns, st.st_size]


def _resolve_model_artifact(models_dir, prefix, mode, meta):
    artifacts = meta.get("artifacts") if isinstance(meta.get("artifacts"), dict) else None
    if artifacts is not None and "onnx" in artifacts:
        onnx_name = str(artifacts.get("onnx") or "").strip()
        if onnx_name:
            cand = models_dir / onnx_name
            if cand.is_file():
                return cand
    else:
        cand = models_dir / f"{prefix}_{mode}.onnx"
        if cand.is_file():
            return cand
    pt_name = str((artifacts or {}).get("pt") or f"{prefix}_{mode}.pt").strip()
    if pt_name:
        cand = models_dir / pt_name
        if cand.is_file():
            return cand
    return None


def _prediction_cache_fingerprint(mode, meta, data, models_dir, rows, pose_by_id):
    art_path = _resolve_model_artifact(models_dir, "temporal", mode, meta)
    art_sig = None
    if art_path is not None:
        st = art_path.stat()
        art_sig = [art_path.name, st.st_mtime_ns, st.st_size]
    cfg = meta.get("config") if isinstance(meta.get("config"), dict) else {}
    row_sigs = []
    for r in rows:
        pose_file = str((pose_by_id.get(r["id"]) or {}).get("pose_file", ""))
        if not pose_file:
            continue
        acc_file = str(r.get("acc_file") or "")
        row_sigs.append([
            str(r["id"]),
            pose_file,
            *_file_sig(data / pose_file),
            acc_file,
            *_file_sig(data / acc_file if acc_file else None),
        ])
    row_sigs.sort()
    payload = {
        "version": 3,
        "preprocess_version": cfg.get("preprocess_version", 2),
        "min_coverage": float(cfg.get("min_coverage", 0.2)),
        "mode": mode,
        "classes": list(meta.get("classes") or ()),
        "trained_sample_ids": sorted(meta.get("trained_sample_ids") or ()),
        "label_fingerprint": meta.get("label_fingerprint", ""),
        "onnx_max_diff": meta.get("onnx_max_diff"),
        "artifact": art_sig,
        "rows": row_sigs,
    }
    raw = json.dumps(payload, sort_keys=True, ensure_ascii=False, separators=(",", ":")).encode("utf-8")
    return hashlib.sha256(raw).hexdigest()


def _load_temporal_predictions(data, rows, pose_by_id):
    """Load or compute cached temporal predictions without slowing Step 1 runs."""
    models_dir = data / "models"
    has_reviewed = (models_dir / "temporal_reviewed.json").is_file()
    has_preview = (models_dir / "temporal_preview.json").is_file()
    if not has_reviewed and not has_preview:
        return {}
    try:
        import temporal as temporal_mod
    except ImportError:
        cache = read(models_dir / "temporal_predictions.json")
        if not isinstance(cache, dict) or cache.get("version") != 3:
            return {}
        mode = cache.get("model_mode")
        if mode not in ("reviewed", "preview"):
            return {}
        meta_path = models_dir / f"temporal_{mode}.json"
        if not meta_path.is_file():
            return {}
        meta = read(meta_path)
        if not _is_compatible_temporal_meta(meta):
            return {}
        expected_fp = _prediction_cache_fingerprint(mode, meta, data, models_dir, rows, pose_by_id)
        if cache.get("fingerprint") != expected_fp:
            return {}
        return cache
    if hasattr(temporal_mod, "predict_dataset"):
        try:
            doc = temporal_mod.predict_dataset(rows, data, pose_by_id, models_dir)
            return doc if isinstance(doc, dict) else {}
        except Exception as exc:
            # onnxruntime errors (e.g. InvalidArgument) subclass Exception, not RuntimeError;
            # optional prediction hints must never abort render().
            print(f"시계열 예측 캐시 갱신 생략 · {exc}", file=sys.stderr)
            return {}
    return {}


def next_steps(action, profile, data, catalog, rows, model, pose_by_id=None, *, preview=False, train_deferred=False):
    """Return context-aware (label, command) suggestions for the current dataset state."""
    base = _cmd_prefix(profile)
    review_cmd = f"open {data / 'review.html'}"
    import_cmd = f"{base} import ~/Downloads/motion-decisions.json"
    if action == "check":
        return [("새 세션 1건 수집", f"{base} sync --limit 1")]

    ready_items = [i for i in catalog.values() if i.get("status") == "ready"]
    ready_count = len(ready_items)
    queued_count = sum(1 for i in catalog.values() if i.get("status") == "queued")
    v1_ready = sum(
        1 for i in ready_items
        if read(data / "sessions" / i["session_id"] / "source.json").get("schema_version", 1) < 2
    )
    pending_count = sum(1 for r in rows if r.get("decision") == "pending")
    poses = pose_by_id if pose_by_id is not None else _load_pose_index(data, catalog)
    unposed_count = sum(1 for r in rows if not (poses.get(r["id"]) or {}).get("pose_file"))
    qa_count = sum(1 for r in rows if (poses.get(r["id"]) or {}).get("qa_preview"))
    current_accepted_rows = [
        r for r in rows
        if r.get("decision") == "accept" and learn.is_trainable_movement(r.get("movement"))
    ]
    current_accepted = sorted(r["id"] for r in current_accepted_rows)
    base_code, _ = learn.model_status(rows, model)
    needs_retrain = bool(current_accepted) and base_code != "latest"
    temporal_model = read(data / "models/temporal_reviewed.json")
    t_cfg = (temporal_model.get("config") or {}) if isinstance(temporal_model, dict) else {}
    min_cov = float(t_cfg.get("min_coverage", 0.2))
    min_cls = int(t_cfg["min_class_samples"]) if "min_class_samples" in t_cfg else 1
    eligible_posed = []
    for r in rows:
        if r.get("decision") != "accept":
            continue
        mov = str(r.get("movement", "")).strip()
        if not mov:
            continue
        p_meta = poses.get(r["id"]) or {}
        pose_rel = p_meta.get("pose_file")
        if not pose_rel:
            continue
        if p_meta.get("core_span_valid") is False:
            continue
        pose_path = data / pose_rel
        if p_meta.get("core_span_valid") is True and "core_frames" in p_meta:
            frames = p_meta.get("core_frames")
            cov = p_meta.get("target_coverage")
        elif pose_path.is_file():
            core_stats = _npz_core_stats(pose_path, r)
            if core_stats is not None:
                frames, cov = core_stats
            else:
                frames = p_meta.get("core_frames", p_meta.get("frames"))
                cov = p_meta.get("target_coverage")
        else:
            frames = p_meta.get("core_frames", p_meta.get("frames"))
            cov = p_meta.get("target_coverage")
        if cov is not None and not (float(cov) >= min_cov):
            continue
        if frames is not None and int(frames) < 2:
            continue
        eligible_posed.append(r)
    if min_cls > 1:
        cls_counts = Counter(str(r.get("movement", "")).strip() for r in eligible_posed)
        posed_accepted = [r for r in eligible_posed if cls_counts[str(r.get("movement", "")).strip()] >= min_cls]
    else:
        posed_accepted = eligible_posed
    posed_classes = {str(r.get("movement", "")).strip() for r in posed_accepted}
    temporal_ready = len(posed_classes) >= 2
    t_fp_stale = False
    if temporal_model and "label_fingerprint" in temporal_model:
        t_fv = int(temporal_model.get("feature_version", 2))
        t_cur_fp = learn.label_fingerprint(((r["id"], r.get("movement")) for r in posed_accepted), feature_version=t_fv)
        t_fp_stale = temporal_model["label_fingerprint"] != t_cur_fp
    t_cv = (((temporal_model.get("evaluation") or {}).get("cross_day_group_kfold") or {}) if isinstance(temporal_model, dict) else {})
    t_eval_stale = bool(t_cv.get("evaluated")) and not _is_valid_temporal_cv_eval(t_cv)
    temporal_stale = temporal_ready and (
        not temporal_model
        or not _is_compatible_temporal_meta(temporal_model)
        or t_eval_stale
        or sorted(temporal_model.get("trained_sample_ids") or ()) != sorted(r["id"] for r in posed_accepted)
        or t_fp_stale
    )

    steps = []
    if action == "sync":
        if unposed_count > 0:
            steps.append(("타인 제거 포즈 추출 & QA 프리뷰", f"{base} pose --mask-bystanders"))
        if pending_count > 0:
            steps.append((f"검수 화면 열기 (대기 {pending_count}개)", review_cmd))
            steps.append(("판정 저장 후 반영·재학습", import_cmd))
        elif needs_retrain:
            steps.append(("누적 재학습", f"{base} train"))
        elif queued_count > 0:
            steps.append((f"다음 과거 세션 수집 (대기 {queued_count}건)", f"{base} sync --limit 1"))
    elif action == "pose":
        if pending_count > 0:
            steps.append((f"QA 프리뷰·대기 구간({pending_count}개) 검수", review_cmd))
            steps.append(("판정 저장 후 반영·재학습", import_cmd))
        elif qa_count > 0:
            steps.append((f"QA 프리뷰({qa_count}개) 확인", review_cmd))
        if needs_retrain:
            steps.append(("누적 재학습", f"{base} train"))
        elif queued_count > 0:
            steps.append((f"다음 세션 수집 (대기 {queued_count}건)", f"{base} sync --limit 1"))
        if temporal_stale:
            steps.append(("포즈+가속도 시계열 학습", f"{base} train-temporal"))
    elif action == "import":
        if pending_count > 0:
            steps.append((f"남은 대기 구간({pending_count}개) 이어서 검수", review_cmd))
        elif unposed_count > 0:
            steps.append((f"포즈 미추출 구간({unposed_count}개) 추출", f"{base} pose --mask-bystanders"))
        elif queued_count > 0:
            steps.append((f"다음 세션 수집 (대기 {queued_count}건)", f"{base} sync --limit 1"))
        steps.append(("누적 상태 확인", f"{base} status"))
    elif action == "train":
        if pending_count > 0:
            steps.append((f"남은 대기 구간({pending_count}개) 검수", review_cmd))
        elif unposed_count > 0:
            steps.append((f"포즈 미추출 구간({unposed_count}개) 추출", f"{base} pose --mask-bystanders"))
        elif queued_count > 0:
            steps.append((f"다음 세션 수집 (대기 {queued_count}건)", f"{base} sync --limit 1"))
        if model:
            steps.append(("미학습/대기 샘플 예측 확인", f"{base} predict"))
    elif action == "status":
        if not ready_count:
            steps.append(("첫 세션 수집", f"{base} sync --limit 1"))
        else:
            if v1_ready > 0:
                steps.append((f"v1 세션 {v1_ready}건 업그레이드", f"{base} sync --upgrade-v2"))
            if unposed_count > 0:
                steps.append((f"포즈 미추출 {unposed_count}개 추출", f"{base} pose --mask-bystanders"))
            if pending_count > 0:
                steps.append((f"대기 구간 {pending_count}개 검수", review_cmd))
                steps.append(("검수 저장 후 반영·재학습", import_cmd))
            if needs_retrain:
                steps.append(("누적 재학습", f"{base} train"))
            if temporal_stale:
                steps.append(("포즈+가속도 시계열 학습", f"{base} train-temporal"))
            if not steps and queued_count > 0:
                steps.append((f"다음 세션 수집 (대기 {queued_count}건)", f"{base} sync --limit 1"))
    elif action == "train-temporal":
        if pending_count > 0:
            steps.append((f"남은 대기 구간({pending_count}개) 검수", review_cmd))
        elif unposed_count > 0:
            steps.append((f"포즈 미추출 구간({unposed_count}개) 추출", f"{base} pose --mask-bystanders"))
        elif queued_count > 0:
            steps.append((f"다음 세션 수집 (대기 {queued_count}건)", f"{base} sync --limit 1"))
        target_model = read(data / "models/temporal_preview.json") if preview else temporal_model
        if target_model:
            has_ox = _has_model_onnx(data / "models", "temporal", "preview" if preview else "reviewed", target_model)
            pred_cmd = f"{base} predict-temporal" + (" --preview" if preview else "") + (" --use-onnx" if has_ox else "")
            steps.append(("시계열 예측 확인", pred_cmd))
    elif action in ("train-counter", "count-bout"):
        if action == "train-counter":
            c_mode = "preview" if preview else "reviewed"
            counter_target = read(data / f"models/counter_{c_mode}.json")
            if train_deferred:
                steps.append(("연속 구간 포즈·검수 보강 후 재학습", f"{base} pose --include-bouts"))
                if counter_target:
                    has_ox = _has_model_onnx(data / "models", "counter", c_mode, counter_target)
                    cmd_str = f"{base} count-bout" + (" --preview" if preview else "") + (" --use-onnx" if has_ox else "")
                    steps.append(("기존 모델로 카운팅 확인 (이번 학습 보류됨)", cmd_str))
            elif counter_target:
                has_ox = _has_model_onnx(data / "models", "counter", c_mode, counter_target)
                cmd_str = f"{base} count-bout" + (" --preview" if preview else "") + (" --use-onnx" if has_ox else "")
                steps.append(("연속 구간 자동 카운팅 확인", cmd_str))
            else:
                steps.append(("연속 구간 포즈 추출", f"{base} pose --include-bouts"))
        if pending_count > 0:
            steps.append((f"남은 대기 구간({pending_count}개) 검수", review_cmd))
        elif queued_count > 0:
            steps.append((f"다음 세션 수집 (대기 {queued_count}건)", f"{base} sync --limit 1"))
    elif action in ("predict", "predict-temporal"):
        if pending_count > 0:
            steps.append(("대기 구간 검수", review_cmd))
        elif needs_retrain:
            steps.append(("누적 재학습", f"{base} train"))
        elif queued_count > 0:
            steps.append(("다음 세션 수집", f"{base} sync --limit 1"))
    return steps


def print_next_steps(action, profile, data, catalog, rows, model, pose_by_id=None, *, preview=False, train_deferred=False):
    steps = next_steps(
        action, profile, data, catalog, rows, model,
        pose_by_id=pose_by_id, preview=preview, train_deferred=train_deferred,
    )
    if not steps:
        return
    print("다음 단계:")
    for idx, (label, command) in enumerate(steps, 1):
        print(f"  {idx}) {label}: {command}")


def check(profile, limit):
    """Inspect recent inputs without persisting credentials, workouts or media."""
    env = sources.settings()
    for binary in ("ffmpeg", "ffprobe", "gsutil"):
        print(binary, "설치됨" if shutil.which(binary) else "없음")
    print("GCS 버킷", "설정됨" if env.get("GCS_BUCKET_NAME") else "미설정")
    api = sources.API(profile)
    recent = ordered(api.history())
    print(f"프로필 {profile} · 서버 운동 이력 {len(recent)}건 · 최신 {min(limit, len(recent))}건 점검")
    failed = False
    for item in recent[:limit]:
        sid = item["session_id"]
        print(item["day"], sid)
        try:
            progress, chunks, ref = api.analysis(sid)
            reps = features.events(progress) if progress else features.chunk_events(chunks)
            print("  반복 후보", len(reps), "개")
            print("  추적 박스", len(features.tracking_anchors(chunks)), "개")
            kind = api.video(sid)
            print("  영상", kind, "읽기 가능")
        except SourceError as exc:
            print("  조회 실패", exc)
            failed = True
            continue
        if ref["state"] != "COMPLETED":
            print("  센서", ref["state"] or "없음", "· 영상만 사용 가능")
            continue
        try:
            print("  시간 매핑", len(features.clock_segments(chunks)), "구간")
            api.sensor(sid, ref)
            print("  GCS 센서 객체 메타데이터 조회 성공")
        except (ValueError, SourceError) as exc:
            print("  센서 확인 필요", exc, "· 영상 처리는 가능")
            failed = True
    print_next_steps("check", profile, DATA / str(profile), {}, [], {})
    return int(failed)


def update_catalog(catalog, incoming):
    for sid, source in incoming.items():
        old = catalog.get(sid, {})
        # Already reviewed clips are pinned to the original time axis and source.
        if old.get("status") == "ready":
            if source["source"] == "history":
                old.update(sort=source["sort"], record_id=source["record_id"], archived=source["archived"])
            continue
        if old.get("source") == "history" and source["source"] == "replay":
            continue
        if any(old.get(k) != source.get(k) for k in ("source", "run", "updated")):
            catalog[sid] = dict(source, status="queued", note="처리 대기")
        else:
            old.update(source)


def process(item, profile, api, data, *, extract_bouts=True, allow_upgrade=False):
    sid = item["session_id"]
    replay = item["source"] == "replay"
    notes = []
    needs_sensor = False
    if replay:
        progress, chunks, video, sensor = sources.replay_inputs(item, profile)
        notes.append("로컬 재생본 구간 기준")
    else:
        progress, chunks, ref = api.analysis(sid)
    reps = features.events(progress)
    if not reps and not progress:
        reps = features.chunk_events(chunks)
        if reps:
            notes.append("영상 조각의 상대 시각을 변환함")
    if not reps:
        if allow_upgrade:
            raise SourceError("v2 업그레이드 실패 · 서버 응답에 검증된 반복 구간이 없어 기존 자료를 유지합니다.")
        item.update(status="skipped", note="검증된 미디어 시각의 완전한 반복 없음")
        return

    confirmations = api.confirmations(sid, progress) if (not replay and progress) else []
    anchors = features.tracking_anchors(chunks)
    cuts = features.pause_boundaries(chunks)
    rest_spans = features.rest_events(progress, confirmations, reps)
    bouts = features.bout_spans(progress, reps, confirmations, cuts) if extract_bouts else []

    with tempfile.TemporaryDirectory(dir=data, prefix=".extract-") as tmp:
        work = Path(tmp)
        if not replay:
            video = work / "video.mp4"
            kind = api.video(sid, video)
            sensor = None
            if ref["state"] == "COMPLETED":
                try:
                    sensor = api.sensor(sid, ref, work / "sensor.ndjson")
                except SourceError as exc:
                    notes.append(str(exc))
            needs_sensor = ref["state"] not in (None, "NONE") and not sensor
        digest = hashlib.sha256()
        with video.open("rb") as f:
            for buf in iter(lambda: f.read(1024**2), b""):
                digest.update(buf)
        source_hash = digest.hexdigest()
        expected = (progress or {}).get("media_source_id") or ""
        if not replay and kind == "encoded":
            notes.append("인코딩 대체본 · 반복 경계 검수 필요")
        elif expected.startswith("media-sha256:") and expected.removeprefix("media-sha256:") != source_hash:
            raise SourceError("분석 원본과 영상 해시 불일치")
        dest = work / "output"
        dest.mkdir()
        bout_rows, bout_warnings = [], []
        if extract_bouts and bouts:
            bout_rows, bout_warnings = features.extract_bouts(video, sensor, chunks, bouts, anchors, dest)
            for br in bout_rows:
                br["clip"] = f"sessions/{sid}/" + br["clip"]
                if br["acc_file"]:
                    br["acc_file"] = f"sessions/{sid}/" + br["acc_file"]

        def bout_lookup(rs, re_):
            mid = 0.5 * (rs + re_)
            for idx, br in enumerate(bout_rows):
                os_ = float(br.get("owner_start_sec", br["start_sec"]))
                oe_ = float(br.get("owner_end_sec", br["end_sec"]))
                is_last = idx == len(bout_rows) - 1
                if os_ - 1e-6 <= mid and (mid <= oe_ + 1e-6 if is_last else mid < oe_ - 1e-6):
                    return br["id"]
            for br in bout_rows:
                if br["start_sec"] < re_ and br["end_sec"] > rs:
                    return br["id"]
            return ""

        rows, warnings = features.extract(
            video, sensor, chunks, reps, dest,
            rest_spans=rest_spans, confirmations=confirmations, anchors=anchors, bout_lookup=bout_lookup,
        )
        warnings.extend(bout_warnings)
        if not rows:
            raise SourceError("유효 영상 구간 없음 · " + " / ".join(warnings[:2]))
        for row in rows:
            key = [sid, source_hash, row["movement"], row["start_sec"], row["end_sec"]]
            row["id"] = hashlib.sha256(json.dumps(key).encode()).hexdigest()[:24]
            row["clip"] = f"sessions/{sid}/" + row["clip"]
            if row["acc_file"]:
                row["acc_file"] = f"sessions/{sid}/" + row["acc_file"]
            row.update(session_id=sid, day=item["day"])
        # Attach exact sample_id onto bout rep_events (1-to-1 by span + original movement).
        rep_rows_by_key = {}
        for row in rows:
            if row.get("rest_source") or row.get("sample_kind") == "rest":
                continue
            mov = _canonical_movement(row.get("original_movement", row.get("movement", "")))
            if not mov or mov == "Rest":
                continue
            k = (round(float(row["start_sec"]), 2), round(float(row["end_sec"]), 2), mov)
            rep_rows_by_key.setdefault(k, []).append(row)
        for br in bout_rows:
            bid = br.get("id", "")
            used_row_ids = set()
            for ev in br.get("rep_events") or ():
                if not isinstance(ev, dict):
                    continue
                ev_mov = _canonical_movement(ev.get("movement", ""))
                k = (round(float(ev["start_sec"]), 2), round(float(ev["end_sec"]), 2), ev_mov)
                cands = [r for r in rep_rows_by_key.get(k, ()) if r["id"] not in used_row_ids]
                if len(cands) == 1:
                    ev["sample_id"] = cands[0]["id"]
                    used_row_ids.add(cands[0]["id"])
                elif len(cands) > 1:
                    same_bout = [r for r in cands if bid and r.get("bout_id") == bid]
                    if len(same_bout) == 1:
                        ev["sample_id"] = same_bout[0]["id"]
                        used_row_ids.add(same_bout[0]["id"])
        write(dest / "rows.json", rows)
        write(dest / "tracking.json", {
            "version": 1,
            "coordinate_space": "ymin_xmin_ymax_xmax_0_1000",
            "anchors": anchors,
        })
        write(dest / "bouts.json", {"version": 1, "bouts": bout_rows})
        write(dest / "source.json", dict(
            schema_version=2, session_id=sid, source=item["source"], run=item.get("run"),
            video_sha256=source_hash, media_source_id=expected, warnings=warnings, candidates=len(reps),
            tracking_anchors=len(anchors), rest_candidates=len(rest_spans),
            bout_count=len(bout_rows), confirmed_records=len(confirmations),
        ))
        final = data / "sessions" / sid
        if final.exists():
            if not allow_upgrade:
                # A crash after committing a session but before persisting the catalog.
                raise SourceError("이미 존재하는 세션 경로를 확인하세요.")
            old_source = read(final / "source.json")
            old_rows = read(final / "rows.json")
            old_rows = old_rows if isinstance(old_rows, list) else []
            if old_source.get("video_sha256") != source_hash:
                raise SourceError("영상 해시 불일치 · 기존 검수 세션 유지")
            new_ids = {r["id"] for r in rows}
            with _decisions_lock(data):
                decisions = read(data / "decisions.json")
                if any(
                    decisions.get(old_row["id"]) in ("accept", "reject") and old_row["id"] not in new_ids
                    for old_row in old_rows
                ):
                    raise SourceError("기존 판정 구간이 누락되어 업그레이드를 중단했습니다.")
                backup = work / "backup_old"
                final.rename(backup)
                try:
                    dest.rename(final)
                except BaseException:
                    backup.rename(final)
                    raise
        else:
            dest.rename(final)
        notes.extend(warnings[:2])
        if len(warnings) > 2:
            notes.append(f"경고 {len(warnings)}건")
        item.update(status="ready", note=" · ".join(notes), count=len(rows))
        if needs_sensor:
            item["needs_sensor"] = True
        else:
            item.pop("needs_sensor", None)


def retry_sensor(item, api, data):
    sid = item["session_id"]
    folder = data / "sessions" / sid
    progress, chunks, ref = api.analysis(sid)
    stored = read(folder / "source.json")
    if (stored.get("media_source_id") or "") != ((progress or {}).get("media_source_id") or ""):
        raise SourceError("분석 영상 변경 · 원래 판정과 영상만 유지")
    if ref["state"] != "COMPLETED":
        raise SourceError("센서 처리 미완료")
    with tempfile.TemporaryDirectory(dir=data, prefix=".sensor-") as tmp:
        path = api.sensor(sid, ref, Path(tmp) / "sensor.ndjson")
        times, points = features._acceleration(path, chunks)
    rows = read(folder / "rows.json")
    pending_acc = []
    for row in rows:
        core_start, core_end = row["start_sec"], row["end_sec"]
        clip_start = row.get("clip_start_sec", core_start)
        clip_end = row.get("clip_end_sec", core_end)
        row.update(features._chest(times, points, core_start, core_end))
        series = features._acc_series(times, points, clip_start, clip_end, core_start, core_end)
        if series is not None:
            key = Path(row["clip"]).stem
            pending_acc.append((row, f"acc/{key}.json", series))
    usable = sum(row["acc_x"] is not None for row in rows)
    if usable:
        if pending_acc:
            (folder / "acc").mkdir(mode=0o700, exist_ok=True)
            for row, acc_rel, series in pending_acc:
                write(folder / acc_rel, series)
                row["acc_file"] = f"sessions/{sid}/{acc_rel}"
        write(folder / "rows.json", rows)
        bouts_path = folder / "bouts.json"
        if bouts_path.is_file():
            bout_doc = read(bouts_path)
            bouts_updated = False
            for bout in bout_doc.get("bouts") or []:
                series = features._acc_series(
                    times, points, bout["clip_start_sec"], bout["clip_end_sec"],
                    bout["start_sec"], bout["end_sec"],
                )
                if series is not None:
                    (folder / "bouts").mkdir(mode=0o700, exist_ok=True)
                    acc_rel = f"bouts/{bout['id']}_acc.json"
                    write(folder / acc_rel, series)
                    bout["acc_file"] = f"sessions/{sid}/{acc_rel}"
                    bouts_updated = True
            if bouts_updated:
                write(bouts_path, bout_doc)
        item.pop("needs_sensor")
        item["note"] = f"가속도 복원 {usable}/{len(rows)}개"


def _clip_local_anchors(anchors, clip_start, clip_end):
    local = []
    for a in anchors or ():
        t = float(a["t"])
        if clip_start - 2.0 <= t <= clip_end + 2.0:
            local.append({
                "t": round(t - clip_start, 3),
                "box_2d": a["box_2d"],
                "confidence": a["confidence"],
            })
    if local:
        return local
    mid = 0.5 * (clip_start + clip_end)
    nearest = None
    best_dt = None
    for a in anchors or ():
        dt = abs(float(a["t"]) - mid)
        if dt <= 10.0 and (best_dt is None or dt < best_dt):
            best_dt = dt
            nearest = a
    if nearest is None:
        return []
    return [{
        "t": round(float(nearest["t"]) - clip_start, 3),
        "box_2d": nearest["box_2d"],
        "confidence": nearest["confidence"],
        "nearest": True,
    }]


def samples(data, catalog):
    with _decisions_lock(data):
        decisions = read(data / "decisions.json")
        relabels = read(data / "relabels.json")
    for item in ordered(catalog):
        rows = []
        if item["status"] == "ready":
            rows = read(data / "sessions" / item["session_id"] / "rows.json")
            if not rows:
                raise SourceError("저장한 샘플 목록이 없습니다. " + item["session_id"])
            for row in rows:
                row["decision"] = decisions.get(row["id"], "pending")
                orig_movement = row["movement"]
                row["original_movement"] = orig_movement
                custom = relabels.get(row["id"])
                if isinstance(custom, str) and custom.strip():
                    canon_custom = _canonical_movement(custom)
                    if canon_custom != _canonical_movement(orig_movement):
                        row["movement"] = canon_custom
                        row["relabeled"] = True
                    else:
                        row["relabeled"] = False
                else:
                    row["relabeled"] = False
                is_rest = (row.get("movement") or "").strip().casefold() in ("rest", "휴식")
                if row["relabeled"]:
                    row["sample_kind"] = "rest" if is_rest else "rep"
                else:
                    row.setdefault("sample_kind", "rest" if is_rest else "rep")
                row.setdefault("clip_start_sec", row["start_sec"])
                row.setdefault("clip_end_sec", row["end_sec"])
                row.setdefault("core_offset_start", 0.0)
                row.setdefault("core_offset_end", row["seconds"])
                row.setdefault("clip_fps", "")
                row.setdefault("acc_file", "")
                row.setdefault("confirmation_status", "unconfirmed")
                row.setdefault("tracking_boxes", 0)
                row.setdefault("bout_id", "")
                row.setdefault("rest_source", "")
        yield item, rows


def render(data, catalog):
    review, rows = [], []
    model = read(data / "models/reviewed.json")
    view_keys = (
        "id", "movement", "original_movement", "relabeled", "clip", "decision",
        "black_frames_10fps", "start_sec", "end_sec",
        "sample_kind", "clip_start_sec", "clip_end_sec", "core_offset_start", "core_offset_end",
        "confirmation_status", "tracking_boxes", "rest_source",
    )
    pose_by_id = _load_pose_index(data, catalog)
    batches = list(samples(data, catalog))
    rows = [r for _, batch in batches for r in batch]
    expected_input_ids = learn.trainable_model_sample_ids(rows)
    pred_doc = _load_temporal_predictions(data, rows, pose_by_id)
    preds = pred_doc.get("predictions") if isinstance(pred_doc.get("predictions"), dict) else {}
    for item, batch in batches:
        sid = item["session_id"]
        sess_dir = data / "sessions" / sid
        tracking_doc = read(sess_dir / "tracking.json") if (sess_dir / "tracking.json").is_file() else {}
        anchors = tracking_doc.get("anchors") if isinstance(tracking_doc, dict) else []
        exp_models = learn.expected_session_models(sid, batch, expected_input_ids)
        train_code, train_label = learn.session_train_status(item, batch, model, expected_models=exp_models)
        view = []
        for r in batch:
            p_meta = pose_by_id.get(r["id"]) or {}
            pred = preds.get(r["id"]) if isinstance(preds.get(r["id"]), dict) else {}
            local_anchors = _clip_local_anchors(anchors, float(r["clip_start_sec"]), float(r["clip_end_sec"]))
            view.append(dict(
                {k: r[k] for k in view_keys},
                has_sensor=r["acc_x"] is not None,
                anchors=local_anchors,
                qa_preview=p_meta.get("qa_preview", ""),
                pred_movement=pred.get("pred", ""),
                pred_conf=pred.get("conf"),
                pred_top2=pred.get("top2", ""),
                pred_top2_conf=pred.get("top2_conf"),
                pred_trained=bool(pred.get("trained", False)),
            ))
        review.append(dict(item, rows=view, train_status_code=train_code, train_status_label=train_label))
    all_movements = sorted({
        m for r in rows for m in (r["movement"], r["original_movement"])
        if isinstance(m, str) and m.strip()
    } | {"Rest"})
    profile = int(data.name) if data.name.isdigit() else 1
    template = (HERE / "review.html").read_text()
    encoded = json.dumps(review, ensure_ascii=False).replace("<", r"\u003c")
    encoded_movements = json.dumps(all_movements, ensure_ascii=False).replace("<", r"\u003c")
    pred_meta = {
        "mode": pred_doc.get("model_mode", "") if isinstance(pred_doc, dict) else "",
        "classes": list(pred_doc.get("model_classes") or ()) if isinstance(pred_doc, dict) else [],
    }
    encoded_pred_meta = json.dumps(pred_meta, ensure_ascii=False).replace("<", r"\u003c")
    html = (
        template.replace("__DATA__", encoded)
        .replace("__MOVEMENTS__", encoded_movements)
        .replace("__PRED_META__", encoded_pred_meta)
        .replace("__CMD_PREFIX__", _cmd_prefix(profile))
    )
    write(data / "review.html", html)
    buf = io.StringIO()
    out = csv.DictWriter(buf, fieldnames=FIELDS, extrasaction="ignore")
    out.writeheader()
    out.writerows(rows)
    write(data / "features.csv", buf.getvalue())
    days = sorted({r["day"] for r in rows})
    val_day = days[-1] if len(days) >= 2 else None
    manifest_lines = []
    for r in rows:
        sid = r["session_id"]
        sess_dir = data / "sessions" / sid
        p_meta = pose_by_id.get(r["id"]) or {}
        entry = {k: r[k] for k in FIELDS}
        entry["original_movement"] = r["original_movement"]
        entry["relabeled"] = r["relabeled"]
        entry["tracking_file"] = f"sessions/{sid}/tracking.json" if (sess_dir / "tracking.json").is_file() else ""
        entry["bouts_file"] = f"sessions/{sid}/bouts.json" if (sess_dir / "bouts.json").is_file() else ""
        entry["pose_file"] = p_meta.get("pose_file", "")
        entry["pose_coverage"] = p_meta.get("target_coverage")
        entry["pose_kpt_score"] = p_meta.get("mean_kpt_score")
        entry["qa_preview"] = p_meta.get("qa_preview", "")
        entry["split"] = "val" if (val_day and r["day"] == val_day) else "train"
        manifest_lines.append(json.dumps(entry, ensure_ascii=False, allow_nan=False))
    write(data / "manifest.jsonl", "\n".join(manifest_lines) + ("\n" if manifest_lines else ""))
    print("원본", len(catalog), "건", dict(Counter(i["status"] for i in catalog.values())))
    kinds = dict(Counter(r["sample_kind"] for r in rows))
    anchored = sum(1 for r in rows if r["tracking_boxes"] > 0)
    posed = sum(1 for r in rows if (pose_by_id.get(r["id"]) or {}).get("pose_file"))
    print("반복 후보", len(rows), "개", dict(Counter(r["decision"] for r in rows)),
          "· 종류", kinds, "· 추적앵커", f"{anchored}/{len(rows)}", "· 포즈", f"{posed}/{len(rows)}")
    print("검수 화면", data / "review.html")
    print("매니페스트", data / "manifest.jsonl")
    return rows


def commit_decisions(data, catalog, file, replace):
    payload = read(file)
    changes = payload.get("decisions")
    if payload.get("version") != 2 or not isinstance(changes, dict) or not changes:
        raise SourceError("현재 검수 화면에서 내보낸 motion-decisions.json이 필요합니다.")
    orig_by_id = {r["id"]: r["original_movement"] for _, rows in samples(data, catalog) for r in rows}
    valid = set(orig_by_id)
    if not set(changes) <= valid or not set(changes.values()) <= {"pending", "accept", "reject"}:
        raise SourceError("샘플 ID나 판정 값이 현재 자료와 다릅니다.")
    relabel_updates = payload.get("relabels")
    raw_complete = payload.get("relabels_complete")
    if raw_complete is not None and not isinstance(raw_complete, bool):
        raise SourceError("relabels_complete 값은 불리언(true/false)이어야 합니다.")
    relabels_complete = bool(raw_complete)
    if relabel_updates is not None:
        if not isinstance(relabel_updates, dict) or not set(relabel_updates) <= valid:
            raise SourceError("종목 교정 항목의 샘플 ID가 현재 자료와 다릅니다.")
        if not all(isinstance(v, str) for v in relabel_updates.values()):
            raise SourceError("종목 교정 값은 문자열이어야 합니다.")
    with _decisions_lock(data):
        saved = read(data / "decisions.json")
        if not replace and any(saved.get(k, "pending") not in ("pending", v) for k, v in changes.items()):
            raise SourceError("기존 판정과 충돌합니다. 의도한 수정인 경우에만 import 명령에 --replace를 붙이세요.")
        saved_relabels = read(data / "relabels.json")
        rel_path = data / "relabels.json"
        orig_rel_bytes = None
        rel_written = False
        if relabel_updates is not None:
            normalized = {}
            for k, v in relabel_updates.items():
                cleaned = _canonical_movement(v)
                target = "" if (not cleaned or cleaned == _canonical_movement(orig_by_id[k])) else cleaned
                if not replace and _canonical_movement(saved_relabels.get(k, "")) not in ("", target):
                    raise SourceError("기존 종목 교정과 충돌합니다. 의도한 수정인 경우에만 import 명령에 --replace를 붙이세요.")
                normalized[k] = target
            if relabels_complete:
                for k in changes:
                    if k in normalized:
                        continue
                    if not replace and _canonical_movement(saved_relabels.get(k, "")) != "":
                        raise SourceError("기존 종목 교정과 충돌합니다. 의도한 수정인 경우에만 import 명령에 --replace를 붙이세요.")
                    normalized[k] = ""
            orig_rel_bytes = rel_path.read_bytes() if rel_path.is_file() else None
            for k, target in normalized.items():
                if target:
                    saved_relabels[k] = target
                else:
                    saved_relabels.pop(k, None)
            write(rel_path, saved_relabels)
            rel_written = True
        saved.update(changes)
        try:
            write(data / "decisions.json", saved)
        except BaseException as dec_exc:
            if rel_written:
                try:
                    if orig_rel_bytes is not None:
                        with tempfile.NamedTemporaryFile("wb", dir=rel_path.parent, delete=False) as f:
                            f.write(orig_rel_bytes)
                            tmp_rb = Path(f.name)
                        tmp_rb.replace(rel_path)
                    else:
                        rel_path.unlink(missing_ok=True)
                except BaseException as rb_exc:
                    raise SourceError(f"판정 저장 실패 후 종목 교정 파일 복구에도 실패했습니다: write={dec_exc}; rollback={rb_exc}") from dec_exc
            raise


def repair_v2_bouts(sess_dir):
    """Backfill omitted overlapping rep_events inside an existing v2 bouts.json without touching rows/decisions."""
    rows_path = sess_dir / "rows.json"
    bouts_path = sess_dir / "bouts.json"
    if not rows_path.is_file() or not bouts_path.is_file():
        return 0, 0
    rows = read(rows_path)
    bout_doc = read(bouts_path)
    if not isinstance(rows, list) or not isinstance(bout_doc, dict):
        return 0, 0
    bouts = bout_doc.get("bouts")
    if not isinstance(bouts, list) or not bouts:
        return 0, 0

    rep_rows = []
    for row in rows:
        if not isinstance(row, dict):
            continue
        if row.get("rest_source") or row.get("sample_kind") == "rest":
            continue
        mov = str(row.get("movement", "")).strip()
        if not mov or mov.casefold() in ("rest", "휴식"):
            continue
        rs = float(row.get("start_sec", 0.0))
        re_ = float(row.get("end_sec", 0.0))
        if re_ <= rs:
            continue
        rep_rows.append((rs, re_, mov, str(row.get("id") or "")))

    repaired_bouts = 0
    total_added = 0
    for bout in bouts:
        if not isinstance(bout, dict):
            continue
        ws = float(bout.get("start_sec", 0.0))
        we = float(bout.get("end_sec", 0.0))
        if we <= ws:
            continue
        clip_start = float(bout.get("clip_start_sec", 0.0))
        existing_events = list(bout.get("rep_events") or [])
        existing_keys = {
            (round(float(ev["start_sec"]), 2), round(float(ev["end_sec"]), 2), _canonical_movement(ev.get("movement", "")))
            for ev in existing_events
            if isinstance(ev, dict) and "start_sec" in ev and "end_sec" in ev
        }
        added_in_bout = 0
        for rs, re_, mov, sample_id in rep_rows:
            if not (rs < we - 1e-6 and re_ > ws + 1e-6):
                continue
            key = (round(rs, 2), round(re_, 2), _canonical_movement(mov))
            if key in existing_keys:
                continue
            ev_obj = {
                "movement": mov,
                "start_sec": round(rs, 4),
                "end_sec": round(re_, 4),
                "local_start_sec": round(rs - clip_start, 4),
                "local_end_sec": round(re_ - clip_start, 4),
            }
            if sample_id:
                ev_obj["sample_id"] = sample_id
            existing_events.append(ev_obj)
            existing_keys.add(key)
            added_in_bout += 1
        if added_in_bout > 0:
            existing_events.sort(key=lambda ev: (float(ev["start_sec"]), float(ev["end_sec"]), str(ev.get("movement", ""))))
            bout["rep_events"] = existing_events
            movements = list(bout.get("movements") or [])
            for ev in existing_events:
                m = str(ev.get("movement", "")).strip()
                if m and m not in movements:
                    movements.append(m)
            bout["movements"] = movements
            repaired_bouts += 1
            total_added += added_in_bout

    if repaired_bouts > 0:
        write(bouts_path, bout_doc)
    return repaired_bouts, total_added


def sync(data, catalog, args):
    raw_targets = getattr(args, "sessions", None) or []
    target_sids = []
    seen_targets = set()
    for raw_sid in raw_targets:
        sid = str(raw_sid or "").strip()
        if not sources.valid_id(sid, args.profile):
            raise SourceError(f"프로필 {args.profile}에 맞지 않는 세션 ID: {sid}")
        if sid not in seen_targets:
            seen_targets.add(sid)
            target_sids.append(sid)

    from_disk = sources.replays(args.profile)
    api, unavailable = None, False
    if not args.offline:
        try:
            api = sources.API(args.profile)
            remote = api.history()
            print("서버 운동 이력", len(remote), "건 · 활성 및 보관 포함")
            update_catalog(catalog, remote)
        except SourceError as exc:
            print(f"{exc} · 전체 목록 미확인, 로컬 자료만 처리합니다.", file=sys.stderr)
            api, unavailable = None, True
    update_catalog(catalog, from_disk)
    write(data / "catalog.json", catalog)
    extract_bouts = not getattr(args, "no_bouts", False)
    upgrade_v2 = getattr(args, "upgrade_v2", False)
    upgrade_failed = False
    target_unavailable = False
    count = 0
    if target_sids:
        missing = [sid for sid in target_sids if sid not in catalog]
        if missing:
            raise SourceError(f"카탈로그에서 세션을 찾을 수 없습니다: {', '.join(missing)}")
        queue = [catalog[sid] for sid in target_sids]
    else:
        queue = ordered(catalog)
        if args.limit and not args.retry:
            # A single unavailable file must not block every subsequent --limit 1 run.
            queue.sort(key=lambda item: item["status"] == "failed")
    for item in queue:
        sid = item["session_id"]
        if args.limit and count >= args.limit:
            break
        if api and args.retry and item.get("needs_sensor"):
            count += 1
            try:
                retry_sensor(item, api, data)
            except SourceError as exc:
                item["note"] = str(exc)
            except (OSError, ValueError, TypeError, KeyError):
                item["note"] = "센서 복원 실패 · 기존 영상 구간 유지"
            write(data / "catalog.json", catalog)
            print(f"[{count}] {sid}", item["note"], flush=True)
            continue
        if item["status"] == "ready":
            if upgrade_v2:
                src_meta = read(data / "sessions" / sid / "source.json")
                if src_meta.get("schema_version", 1) < 2 and (item["source"] == "replay" or api):
                    count += 1
                    print(f"[{count}] {item['day']} {sid} (v2 업그레이드)", flush=True)
                    try:
                        process(item, args.profile, api, data, extract_bouts=extract_bouts, allow_upgrade=True)
                    except (SourceError, OSError, ValueError, KeyError, TypeError, AttributeError, subprocess.SubprocessError) as exc:
                        reason = str(exc) if isinstance(exc, SourceError) else type(exc).__name__
                        item["note"] = f"v2 업그레이드 실패 · {reason}"
                        upgrade_failed = True
                    write(data / "catalog.json", catalog)
                    print(item["status"], item.get("count", 0), item["note"], flush=True)
                elif src_meta.get("schema_version", 1) < 2:
                    print(f"[업그레이드 불가] {sid} · 서버 이력/영상 접근이 필요해 v2 업그레이드를 수행할 수 없습니다.", file=sys.stderr)
                    if target_sids:
                        target_unavailable = True
                elif src_meta.get("schema_version", 1) >= 2:
                    repaired_bouts, added_reps = repair_v2_bouts(data / "sessions" / sid)
                    if repaired_bouts > 0:
                        print(f"[bout 보정] {item['day']} {sid} · {repaired_bouts}구간 누락 반복 {added_reps}개 복구", flush=True)
            elif target_sids:
                print(f"[건너뜀] {sid} 이미 ready", flush=True)
            continue
        if item["status"] == "skipped" and not args.retry:
            if target_sids:
                print(f"[건너뜀] {sid} 이미 skipped · --retry 로 재시도 가능", flush=True)
            continue
        folder = data / "sessions" / sid
        if folder.is_dir() and (folder / "rows.json").is_file():
            item.update(status="ready", count=len(read(folder / "rows.json")), note="이전 실행 결과 복구")
            write(data / "catalog.json", catalog)
            continue
        if item["source"] == "history" and not api:
            if target_sids:
                target_unavailable = True
            continue
        count += 1
        print(f"[{count}] {item['day']} {sid}", flush=True)
        try:
            process(item, args.profile, api, data, extract_bouts=extract_bouts)
        except (SourceError, OSError, ValueError, KeyError, TypeError, AttributeError, subprocess.SubprocessError) as exc:
            reason = str(exc) if isinstance(exc, SourceError) else type(exc).__name__
            item.update(status="failed", note=reason)
        write(data / "catalog.json", catalog)
        print(item["status"], item.get("count", 0), item["note"], flush=True)
        if count == 1 and args.limit != 1:
            render(data, catalog)
    if target_sids:
        other_failed = [sid for sid, it in catalog.items() if sid not in seen_targets and it["status"] == "failed"]
        if other_failed:
            print(f"참고: 미지정 과거 실패 세션 {len(other_failed)}건은 별도 유지됨 (--retry로 재시도 가능)")
        return target_unavailable or upgrade_failed or any(catalog[sid]["status"] == "failed" for sid in target_sids)
    return unavailable or upgrade_failed or any(i["status"] == "failed" for i in catalog.values())


def main():
    parser = argparse.ArgumentParser(description="FormBuddy 로컬 운동 검수와 학습")
    parser.add_argument("--profile", type=int, default=1, help="원본 프로필 (기본 1)")
    cmd = parser.add_subparsers(dest="action", required=True)
    check_cmd = cmd.add_parser("check", help="운동 이력과 영상·센서 접근 점검 (로컬 데이터 변경 없음)")
    check_cmd.add_argument("--limit", type=int, default=1, help="점검할 최신 운동 수 (기본 1)")
    sync_cmd = cmd.add_parser("sync", help="최근 업로드부터 아직 처리하지 않은 기록을 차례로 처리")
    sync_cmd.add_argument("--limit", type=int, help="이번에 처리할 최대 운동 수")
    sync_cmd.add_argument("--offline", action="store_true", help="저장된 재생 결과만 사용")
    sync_cmd.add_argument("--retry", action="store_true", help="반복 구간이 없던 세션과 접근 실패한 센서도 재시도")
    sync_cmd.add_argument("--no-bouts", action="store_true", help="연속 구간(bout) 클립 추출 생략")
    sync_cmd.add_argument("--upgrade-v2", action="store_true", help="기존 v1 세션을 판정 ID 보존 하에 v2로 재추출")
    sync_cmd.add_argument("--session", action="append", dest="sessions", help="특정 session_id만 지정해 수집 (여러 번 지정 가능)")
    status_cmd = cmd.add_parser("status", help="진행 상황과 검수 화면 갱신")
    status_cmd.add_argument("--all", action="store_true", help="미수집(queued) 세션 전체 표시")
    imp = cmd.add_parser("import", help="검수 결과 병합 후 자동으로 채택본 학습")
    imp.add_argument("file", type=Path)
    imp.add_argument("--replace", action="store_true", help="기존 판정과 충돌 시 해당 파일의 판정 우선")
    trainer = cmd.add_parser("train", help="저장한 검수 결과로 학습")
    trainer.add_argument("--preview", action="store_true", help="미검수 포함 예비 모델")
    predict = cmd.add_parser("predict", help="저장된 검수 모델로 한 구간 예측")
    predict.add_argument("sample", nargs="?", help="features.csv의 id. 기본은 첫 미검수 구간")
    pose_cmd = cmd.add_parser("pose", help="타인 제거 후 본인 17관절 포즈 시계열(.npz)과 QA 프리뷰 생성")
    pose_cmd.add_argument("--session", action="append", dest="sessions", help="특정 원본 session_id만 추출 (여러 번 지정 가능)")
    pose_cmd.add_argument("--limit", type=int, help="처리할 최대 ready 세션 수")
    pose_cmd.add_argument("--include-bouts", action="store_true", help="연속 구간(bouts/*.mp4) 포즈도 함께 추출")
    pose_cmd.add_argument("--qa-per-session", type=int, default=5, help="세션당 생성할 QA 프리뷰 수 (기본 5)")
    pose_cmd.add_argument("--mode", choices=("lightweight", "balanced", "performance"), default="balanced")
    pose_cmd.add_argument("--device", choices=("auto", "cpu", "mps"), default="auto")
    pose_cmd.add_argument("--det-model", help="커스텀 YOLOX ONNX 경로 또는 URL")
    pose_cmd.add_argument("--pose-model", help="커스텀 RTMPose ONNX 경로 또는 URL")
    pose_cmd.add_argument("--mask-bystanders", action="store_true", help="QA 프리뷰에서 타인 영역 블러 처리")
    pose_cmd.add_argument("--fast", action="store_true", help="고속 프리셋 (frame-stride=2, det-stride=3)")
    pose_cmd.add_argument("--frame-stride", type=int, default=None, help="프레임 샘플링 간격 (기본 1, 2=15fps)")
    pose_cmd.add_argument("--det-stride", type=int, default=None, help="YOLOX 탐지 실행 간격 (기본 1, 사이는 RTMPose 추적)")
    pose_cmd.add_argument("--force", action="store_true", help="기존 포즈 파일 덮어쓰기")
    tt_cmd = cmd.add_parser("train-temporal", help="포즈(.npz)+50Hz 가속도 기반 PyTorch 시계열 분류기(TCN) 학습")
    tt_cmd.add_argument("--preview", action="store_true", help="미검수 포함 예비 시계열 모델")
    tt_cmd.add_argument("--epochs", type=int, default=50)
    tt_cmd.add_argument("--batch-size", type=int, default=32)
    tt_cmd.add_argument("--lr", type=float, default=1e-3)
    tt_cmd.add_argument("--device", choices=("auto", "cpu", "mps"), default="auto")
    tt_cmd.add_argument("--min-class-samples", type=int, default=3)
    tt_cmd.add_argument("--min-coverage", type=float, default=0.2)
    tt_cmd.add_argument("--seed", type=int, default=42)
    tt_cmd.add_argument("--no-onnx", action="store_true", help="ONNX 내보내기 생략")
    pt_cmd = cmd.add_parser("predict-temporal", help="저장된 시계열 모델(.pt/.onnx)로 한 구간 예측")
    pt_cmd.add_argument("sample", nargs="?", help="features.csv의 id. 기본은 포즈가 있는 대기/미학습 구간")
    pt_cmd.add_argument("--preview", action="store_true", help="예비 시계열 모델 사용")
    pt_cmd.add_argument("--use-onnx", action="store_true", help="ONNX Runtime으로 추론")
    tc_cmd = cmd.add_parser("train-counter", help="연속 구간(bouts) 포즈+가속도 기반 동작 분할·자동 Rep 카운터 학습")
    tc_cmd.add_argument("--preview", action="store_true", help="미검수 포함 예비 카운터 모델")
    tc_cmd.add_argument("--epochs", type=int, default=40)
    tc_cmd.add_argument("--batch-size", type=int, default=16)
    tc_cmd.add_argument("--lr", type=float, default=1e-3)
    tc_cmd.add_argument("--device", choices=("auto", "cpu", "mps"), default="auto")
    tc_cmd.add_argument("--min-class-samples", type=int, default=3)
    tc_cmd.add_argument("--min-coverage", type=float, default=0.2)
    tc_cmd.add_argument("--seed", type=int, default=42)
    tc_cmd.add_argument("--no-onnx", action="store_true", help="ONNX 내보내기 생략")
    cb_cmd = cmd.add_parser("count-bout", help="저장된 연속 카운터 모델(.pt/.onnx)로 세션/구간 Rep 카운팅")
    cb_cmd.add_argument("--session", help="특정 원본 session_id (기본: bout 포즈가 있는 최신 세션)")
    cb_cmd.add_argument("--bout", help="특정 bout ID만 실행")
    cb_cmd.add_argument("--preview", action="store_true", help="예비 카운터 모델 사용")
    cb_cmd.add_argument("--use-onnx", action="store_true", help="ONNX Runtime으로 추론")
    sh_cmd = cmd.add_parser("shadow-eval", help="로컬 모델 vs Gemini 후보·웹 확정·검수 정답 오프라인 Shadow 비교 (API 호출 없음)")
    sh_cmd.add_argument("--session", help="특정 원본 session_id만 비교")
    sh_cmd.add_argument("--preview", action="store_true", help="예비 모델 사용")
    sh_cmd.add_argument("--use-onnx", action="store_true", help="ONNX Runtime으로 추론")
    sh_cmd.add_argument("--out", type=Path, help="비교 결과를 JSON 파일로 저장할 경로")
    rec_cmd = cmd.add_parser("recommend", help="단일일/누락 핵심 동작을 기준으로 다음 수집 세션 추천 (읽기 전용)")
    rec_cmd.add_argument("--limit", type=int, default=10, help="추천할 최대 세션 수 (기본 10)")
    args = parser.parse_args()
    limit = getattr(args, "limit", None)
    qa_n = getattr(args, "qa_per_session", 0)
    if args.profile <= 0 or args.profile == 10 or (limit is not None and limit < 1) or qa_n < 0:
        parser.error("양수인 원본 프로필과 처리 개수를 지정하세요. 재생용 프로필 10은 제외됩니다.")
    os.umask(0o077)
    if args.action == "check":
        return check(args.profile, args.limit)
    data = DATA / str(args.profile)
    if args.action == "shadow-eval":
        try:
            import shadow as shadow_mod
        except ImportError:
            raise SourceError(
                "Shadow 비교 패키지가 필요합니다. train/.venv/bin/python train/run.py shadow-eval 로 실행하세요."
            ) from None
        catalog = read(data / "catalog.json")
        if any(sid != x["session_id"] or not sources.valid_id(sid, args.profile) for sid, x in catalog.items()):
            raise SourceError("카탈로그 프로필 또는 세션 ID 오류")
        rows = [r for _, batch in samples(data, catalog) for r in batch]
        report = shadow_mod.evaluate_shadow(
            rows, data, catalog,
            _load_pose_index(data, catalog),
            _load_bout_pose_index(data, catalog),
            data / "models",
            session_id=args.session,
            preview=args.preview,
            use_onnx=args.use_onnx,
            out_path=args.out.expanduser() if args.out is not None else None,
        )
        print(shadow_mod.format_shadow_report(report))
        if args.out is not None:
            print(f"Shadow 리포트 저장 · {args.out.expanduser()}")
        return 0
    if args.action == "recommend":
        import recommend as recommend_mod

        catalog = read(data / "catalog.json")
        if any(sid != x["session_id"] or not sources.valid_id(sid, args.profile) for sid, x in catalog.items()):
            raise SourceError("카탈로그 프로필 또는 세션 ID 오류")
        rows = [r for _, batch in samples(data, catalog) for r in batch]
        rec_res = recommend_mod.recommend_sessions(catalog, rows, limit=args.limit)
        print(recommend_mod.format_recommendations(rec_res, profile=args.profile))
        return 0
    (data / "sessions").mkdir(parents=True, exist_ok=True)
    with (data / ".lock").open("a") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            raise SourceError("다른 명령이 실행 중입니다.") from None
        catalog = read(data / "catalog.json")
        if any(sid != x["session_id"] or not sources.valid_id(sid, args.profile) for sid, x in catalog.items()):
            raise SourceError("카탈로그 프로필 또는 세션 ID 오류")
        error = False
        if args.action == "sync":
            if not all(shutil.which(binary) for binary in ("ffmpeg", "ffprobe")):
                raise SourceError("ffmpeg와 ffprobe가 필요합니다.")
            try:
                error = sync(data, catalog, args)
            finally:
                rows = render(data, catalog)
            print_next_steps(args.action, args.profile, data, catalog, rows, read(data / "models/reviewed.json"))
        elif args.action == "pose":
            if not shutil.which("ffmpeg"):
                raise SourceError("QA 프리뷰 생성을 위해 ffmpeg가 필요합니다.")
            try:
                import pose as pose_mod
            except ImportError:
                raise SourceError(
                    "포즈 추출 패키지가 필요합니다. train/.venv/bin/python train/run.py pose 로 실행하세요."
                ) from None
            frame_stride = args.frame_stride if args.frame_stride is not None else (2 if args.fast else 1)
            det_stride = args.det_stride if args.det_stride is not None else (3 if args.fast else 1)
            if frame_stride < 1 or det_stride < 1:
                parser.error("--frame-stride와 --det-stride는 1 이상이어야 합니다.")
            target_sids = []
            seen_pose_sids = set()
            for raw_sid in getattr(args, "sessions", None) or []:
                sid = str(raw_sid or "").strip()
                if not sources.valid_id(sid, args.profile):
                    raise SourceError(f"프로필 {args.profile}에 맞지 않는 세션 ID: {sid}")
                if sid not in seen_pose_sids:
                    seen_pose_sids.add(sid)
                    target_sids.append(sid)
            if target_sids:
                missing_sids = [sid for sid in target_sids if sid not in catalog]
                if missing_sids:
                    raise SourceError(f"카탈로그에서 세션을 찾을 수 없습니다: {', '.join(missing_sids)}")
            try:
                summary = pose_mod.run_pose_extraction(
                    data, catalog,
                    session_ids=target_sids or None,
                    limit=args.limit,
                    include_bouts=args.include_bouts,
                    qa_per_session=args.qa_per_session,
                    mode=args.mode,
                    device=args.device,
                    det_model=args.det_model,
                    pose_model=args.pose_model,
                    mask_bystanders=args.mask_bystanders,
                    force=args.force,
                    frame_stride=frame_stride,
                    det_stride=det_stride,
                )
                print(
                    f"포즈 추출 완료 · 세션 {summary['sessions']}건 · 클립 {summary['clips_processed']}개"
                    f" · 구간 {summary['bouts_processed']}개 · QA프리뷰 {summary['qa_created']}개"
                )
            finally:
                rows = render(data, catalog)
            print_next_steps(args.action, args.profile, data, catalog, rows, read(data / "models/reviewed.json"))
        else:
            if args.action == "import":
                commit_decisions(data, catalog, args.file.expanduser(), args.replace)
            if args.action in ("import", "train", "train-temporal", "train-counter", "count-bout"):
                rows = [r for _, batch in samples(data, catalog) for r in batch]
            else:
                rows = render(data, catalog)
            train_deferred = False
            if args.action in ("import", "train"):
                try:
                    learn.train(rows, data / "models", getattr(args, "preview", False))
                finally:
                    rows = render(data, catalog)
            elif args.action == "train-temporal":
                try:
                    import temporal as temporal_mod
                except ImportError:
                    raise SourceError(
                        "시계열 학습 패키지가 필요합니다. train/.venv/bin/python train/run.py train-temporal 로 실행하세요."
                    ) from None
                try:
                    t_summary = temporal_mod.train_temporal(
                        rows, data, _load_pose_index(data, catalog), data / "models",
                        preview=args.preview,
                        epochs=args.epochs,
                        batch_size=args.batch_size,
                        lr=args.lr,
                        device=args.device,
                        min_class_samples=args.min_class_samples,
                        min_coverage=args.min_coverage,
                        seed=args.seed,
                        export_onnx=not args.no_onnx,
                    )
                    train_deferred = isinstance(t_summary, dict) and t_summary.get("path") is None
                finally:
                    rows = render(data, catalog)
            elif args.action == "predict-temporal":
                try:
                    import temporal as temporal_mod
                except ImportError:
                    raise SourceError(
                        "시계열 예측 패키지가 필요합니다. train/.venv/bin/python train/run.py predict-temporal 로 실행하세요."
                    ) from None
                pose_idx = _load_pose_index(data, catalog)
                mode_name = "preview" if args.preview else "reviewed"
                t_meta = read(data / f"models/temporal_{mode_name}.json")
                if not t_meta:
                    raise SourceError(f"먼저 시계열 모델을 학습하세요: train-temporal{' --preview' if args.preview else ''}")
                trained_set = set(t_meta.get("trained_sample_ids") or ())
                posed_rows = [r for r in rows if (pose_idx.get(r["id"]) or {}).get("pose_file")]
                if args.sample:
                    sample = next((r for r in rows if r["id"] == args.sample), None)
                else:
                    sample = (
                        next((r for r in posed_rows if r["decision"] == "pending"), None)
                        or next((r for r in posed_rows if r["id"] not in trained_set), None)
                        or (posed_rows[0] if posed_rows else None)
                    )
                if not sample:
                    raise SourceError("예측할 포즈 샘플이 없습니다.")
                pose_file = (pose_idx.get(sample["id"]) or {}).get("pose_file", "")
                res = temporal_mod.predict_sample(
                    sample, data, pose_file, data / "models",
                    preview=args.preview, use_onnx=args.use_onnx,
                )
                badge = "이미 학습에 사용됨 (평가 근거 아님)" if res["trained_state"] == "trained" else "미학습 샘플"
                print(sample["id"], sample["day"], sample["decision"], f"[{badge}]", "기존 라벨", sample["movement"])
                print(
                    f"시계열 예측({res['backend']}, acc={'O' if res['has_acc'] else 'X'}): "
                    f"{res['predicted']} ({res['confidence']:.1%}) · top={res['top_k']}"
                )
            elif args.action == "train-counter":
                try:
                    import counter as counter_mod
                except ImportError:
                    raise SourceError(
                        "연속 카운터 학습 패키지가 필요합니다. train/.venv/bin/python train/run.py train-counter 로 실행하세요."
                    ) from None
                bout_poses = _load_bout_pose_index(data, catalog)
                if not bout_poses:
                    raise SourceError(
                        f"연속 구간(bouts) 포즈 파일이 없습니다. 먼저 {_cmd_prefix(args.profile)} pose --include-bouts 를 실행하세요."
                    )
                c_summary = counter_mod.train_counter(
                    rows, data, catalog, bout_poses, data / "models",
                    preview=args.preview,
                    epochs=args.epochs,
                    batch_size=args.batch_size,
                    lr=args.lr,
                    device=args.device,
                    min_class_samples=args.min_class_samples,
                    min_coverage=args.min_coverage,
                    seed=args.seed,
                    export_onnx=not args.no_onnx,
                )
                train_deferred = isinstance(c_summary, dict) and c_summary.get("path") is None
            elif args.action == "count-bout":
                try:
                    import counter as counter_mod
                except ImportError:
                    raise SourceError(
                        "연속 카운터 예측 패키지가 필요합니다. train/.venv/bin/python train/run.py count-bout 로 실행하세요."
                    ) from None
                bout_poses = _load_bout_pose_index(data, catalog)
                if not bout_poses:
                    raise SourceError(
                        f"연속 구간(bouts) 포즈 파일이 없습니다. 먼저 {_cmd_prefix(args.profile)} pose --include-bouts 를 실행하세요."
                    )
                mode_name = "preview" if args.preview else "reviewed"
                c_meta = read(data / f"models/counter_{mode_name}.json")
                if not c_meta:
                    raise SourceError(f"먼저 연속 카운터 모델을 학습하세요: train-counter{' --preview' if args.preview else ''}")
                target_item = None
                if args.session:
                    if args.session not in bout_poses:
                        raise SourceError(f"해당 세션의 연속 구간 포즈가 없습니다: {args.session}")
                    target_item = catalog[args.session]
                else:
                    target_item = next((i for i in ordered(catalog) if i["session_id"] in bout_poses), None)
                if not target_item:
                    raise SourceError("카운팅할 연속 구간 포즈 세션이 없습니다.")
                sid = target_item["session_id"]
                bout_doc = read(data / "sessions" / sid / "bouts.json")
                bouts = list((bout_doc.get("bouts") if isinstance(bout_doc, dict) else None) or [])
                if args.bout:
                    bouts = [b for b in bouts if b.get("id") == args.bout]
                    if not bouts:
                        raise SourceError(f"해당 bout ID를 찾을 수 없습니다: {args.bout}")
                sess_rows = [r for r in rows if r["session_id"] == sid]
                pose_map = bout_poses[sid]
                ownership = counter_mod.compute_bout_ownership(
                    list((bout_doc.get("bouts") if isinstance(bout_doc, dict) else None) or [])
                )
                pred_totals = Counter()
                accepted_totals = Counter()
                auto_totals = Counter()
                total_pending = 0
                confirmed_by_id = {}
                selected_spans = []
                ran = 0
                counter_runtime = counter_mod.load_counter_runtime(
                    data / "models", preview=args.preview, use_onnx=args.use_onnx,
                )
                print(f"{target_item['day']} {sid} · {target_item['title']}")
                for bout in bouts:
                    bid = bout.get("id", "")
                    pose_file = (pose_map.get(bid) or {}).get("pose_file", "")
                    if not pose_file:
                        continue
                    own_tuple = ownership.get(bid)
                    if own_tuple is not None:
                        selected_spans.append((float(own_tuple[0]), float(own_tuple[1])))
                    else:
                        selected_spans.append((
                            float(bout.get("owner_start_sec", bout.get("start_sec", 0.0))),
                            float(bout.get("owner_end_sec", bout.get("end_sec", 0.0))),
                        ))
                    res = counter_mod.predict_bout(
                        bout, data, pose_file, data / "models",
                        session_id=sid, preview=args.preview, use_onnx=args.use_onnx,
                        session_rows=sess_rows, owner_span=own_tuple,
                        runtime=counter_runtime,
                    )
                    ran += 1
                    badge = "이미 학습에 사용됨" if res["trained_state"] == "trained" else "미학습"
                    seg_desc = ", ".join(
                        f"{s['movement']} {s['reps']}회(밀도 {s['density_reps']:.1f}, {s['start_sec']:.1f}-{s['end_sec']:.1f}s)"
                        for s in res["segments"]
                    ) or "운동 없음"
                    accepted_cnt = res.get("accepted_total_reps", res.get("true_total_reps", 0))
                    auto_cnt = res.get("auto_total_reps", accepted_cnt)
                    pend_cnt = res.get("pending_reps", 0)
                    total_pending += pend_cnt
                    ref_txt = (
                        f"채택 {accepted_cnt}회"
                        + (f" (미검수 {pend_cnt}건·미확정, 후보 {auto_cnt}회)" if pend_cnt > 0 else "")
                    )
                    print(
                        f"  [{bid}] {badge} ({res['backend']}, acc={'O' if res['has_acc'] else 'X'})"
                        f" · 예측 {res['total_reps']}회 vs {ref_txt} · {seg_desc}"
                    )
                    for m, c in res["totals_by_movement"].items():
                        pred_totals[m] += c
                    for m, c in (res.get("accepted_totals") or res.get("true_totals") or {}).items():
                        accepted_totals[m] += c
                    for m, c in (res.get("auto_totals") or res.get("true_totals") or {}).items():
                        auto_totals[m] += c
                    for rec in res.get("confirmed_records") or ():
                        rid = rec.get("id")
                        if rid is not None:
                            confirmed_by_id.setdefault(rid, rec)
                if ran == 0:
                    raise SourceError(f"세션 {sid}에 포즈 추출된 연속 구간이 없습니다.")
                selected_spans.sort()
                merged_spans = []
                for sp_s, sp_e in selected_spans:
                    if merged_spans and sp_s <= merged_spans[-1][1] + 1e-3:
                        merged_spans[-1] = (merged_spans[-1][0], max(merged_spans[-1][1], sp_e))
                    else:
                        merged_spans.append((sp_s, sp_e))
                confirmed_totals = Counter()
                partial_confirmed = []
                has_confirmed_reps = False
                for rec in confirmed_by_id.values():
                    mov = str(rec.get("movement") or "").strip()
                    reps_val = rec.get("reps")
                    if rec.get("outcome") != "completed" or not mov or not isinstance(reps_val, (int, float)) or isinstance(reps_val, bool):
                        continue
                    rs, re_ = rec.get("start_sec"), rec.get("end_sec")
                    has_bounds = isinstance(rs, (int, float)) and not isinstance(rs, bool) and isinstance(re_, (int, float)) and not isinstance(re_, bool)
                    if has_bounds:
                        covered = any(ms <= float(rs) + 1e-3 and float(re_) <= me + 1e-3 for ms, me in merged_spans)
                    else:
                        covered = not bool(args.bout)
                    if covered:
                        confirmed_totals[mov] += int(reps_val)
                        has_confirmed_reps = True
                    elif has_bounds:
                        partial_confirmed.append(f"{mov} {int(reps_val)}회({float(rs):.1f}-{float(re_):.1f}s)")
                    else:
                        partial_confirmed.append(f"{mov} {int(reps_val)}회(범위 미기록)")
                conf_txt = f"웹 확정 {dict(sorted(confirmed_totals.items()))}" if has_confirmed_reps else "웹 확정 없음"
                if partial_confirmed:
                    conf_txt += f" · 부분 겹침 웹 확정(직접 비교 제외): {', '.join(partial_confirmed)}"
                status_tag = " (미확정)" if total_pending > 0 else ""
                if args.bout:
                    sp_s, sp_e = merged_spans[0]
                    header = f"구간 합계 ({args.bout}, {sp_s:.1f}-{sp_e:.1f}s)"
                else:
                    header = f"세션 합계 ({ran}구간)"
                print(
                    f"{header}: 예측 {dict(sorted(pred_totals.items()))}"
                    f" · 검수 채택{status_tag} {dict(sorted(accepted_totals.items()))}"
                    f" · 자동 후보 {dict(sorted(auto_totals.items()))} · {conf_txt}"
                )
            elif args.action == "predict":
                model = read(data / "models/reviewed.json")
                if not model:
                    raise SourceError("먼저 두 동작 이상을 채택하고 학습하세요.")
                if args.sample:
                    sample = next((r for r in rows if r["id"] == args.sample), None)
                else:
                    sample = (
                        next((r for r in rows if r["decision"] == "pending"), None)
                        or next((r for r in rows if learn.sample_trained_state(r["id"], model) == "untrained"), None)
                        or (rows[0] if rows else None)
                    )
                if not sample:
                    raise SourceError("해당 구간이 없습니다.")
                state = learn.sample_trained_state(sample["id"], model)
                state_label = {
                    "trained": "이미 학습에 사용됨 (평가 근거 아님)",
                    "untrained": "미학습 샘플",
                    "unknown": "학습 이력 미기록 (train 재실행 필요)",
                }[state]
                print(sample["id"], sample["day"], sample["decision"], f"[{state_label}]", "기존 라벨", sample["movement"])
                print("저장 모델의 예측", learn.predict(sample, model), "· 개별 예측은 정확도 평가에 포함되지 않습니다.")
            else:
                model = read(data / "models/reviewed.json")
                rows_by_sid = {}
                for r in rows:
                    rows_by_sid.setdefault(r["session_id"], []).append(r)
                expected_input_ids = learn.trainable_model_sample_ids(rows)
                st_code, st_detail = learn.model_status(rows, model)
                if st_code == "missing":
                    print(f"모델 상태: {st_detail}")
                elif st_code == "latest":
                    print(f"모델 상태: 최신 ({st_detail})")
                elif st_code == "unknown_provenance":
                    print(f"모델 상태: 재학습필요 (이력 미확인 · {st_detail} · python3 train/run.py train)")
                else:
                    print(f"모델 상태: 재학습필요 ({st_detail} · python3 train/run.py train)")
                all_items = ordered(catalog)
                if getattr(args, "all", False):
                    for item in all_items:
                        sess_rows = rows_by_sid.get(item["session_id"], [])
                        exp_m = learn.expected_session_models(item["session_id"], sess_rows, expected_input_ids)
                        _, label = learn.session_train_status(item, sess_rows, model, expected_models=exp_m)
                        print(item["day"], item["status"], label, item.get("count", 0), item["title"], item["note"])
                else:
                    non_queued = [i for i in all_items if i.get("status") != "queued"]
                    queued_items = [i for i in all_items if i.get("status") == "queued"]
                    for item in non_queued + queued_items[:STATUS_QUEUED_PREVIEW]:
                        sess_rows = rows_by_sid.get(item["session_id"], [])
                        exp_m = learn.expected_session_models(item["session_id"], sess_rows, expected_input_ids)
                        _, label = learn.session_train_status(item, sess_rows, model, expected_models=exp_m)
                        print(item["day"], item["status"], label, item.get("count", 0), item["title"], item["note"])
                    remaining = len(queued_items) - STATUS_QUEUED_PREVIEW
                    if remaining > 0:
                        print(f"... 외 미수집 {remaining}건 대기 (전체 보기: {_cmd_prefix(args.profile)} status --all)")
                t_model = read(data / "models/temporal_reviewed.json")
                if t_model:
                    t_cls = len(t_model.get("classes") or ())
                    t_cnt = len(t_model.get("trained_sample_ids") or ())
                    t_legacy = "" if _is_compatible_temporal_meta(t_model) else " · 구버전(train-temporal 재학습 필요)"
                    cv = ((t_model.get("evaluation") or {}).get("cross_day_group_kfold") or {})
                    if _is_valid_temporal_cv_eval(cv):
                        print(f"시계열 모델(TCN): {t_cls}종 · {t_cnt}샘플 반영 · 교차 날짜 macro-F1 {cv['macro_f1']:.3f} (acc {cv['accuracy']:.1%}){t_legacy}")
                    elif cv.get("evaluated"):
                        print(f"시계열 모델(TCN): {t_cls}종 · {t_cnt}샘플 반영 · 교차 날짜 평가 재검증 필요(구형/운동미포함 · train-temporal 재학습 필요){t_legacy}")
                    else:
                        print(f"시계열 모델(TCN): {t_cls}종 · {t_cnt}샘플 반영 · 교차 날짜 평가 보류{t_legacy}")
                c_model = read(data / "models/counter_reviewed.json")
                if c_model:
                    c_cls = len(c_model.get("classes") or ())
                    c_cnt = len(c_model.get("trained_bout_ids") or ())
                    c_legacy = "" if _is_compatible_counter_meta(c_model) else " · 구버전/휴식별칭 포함(train-counter 재학습 필요)"
                    c_cv = ((c_model.get("evaluation") or {}).get("cross_day_group_kfold") or {})
                    if c_cv.get("evaluated"):
                        c_planned = c_cv.get("planned_folds")
                        c_skipped = c_cv.get("skipped_folds") or 0
                        c_folds = c_cv.get("folds", "?")
                        c_fold_txt = (
                            f"{c_folds}/{c_planned}폴드"
                            if (c_planned and c_skipped > 0)
                            else f"{c_folds}폴드"
                        )
                        print(
                            f"연속 카운터(TCN): {c_cls}종 · {c_cnt}구간 반영"
                            f" · 교차 날짜({c_fold_txt}) rep MAE {c_cv['rep_mae']:.2f} (타이밍 F1 {c_cv['timing_f1']:.3f}){c_legacy}"
                        )
                    else:
                        print(f"연속 카운터(TCN): {c_cls}종 · {c_cnt}구간 반영 · 교차 날짜 평가 보류{c_legacy}")
            print_next_steps(
                args.action, args.profile, data, catalog, rows, read(data / "models/reviewed.json"),
                preview=getattr(args, "preview", False),
                train_deferred=train_deferred,
            )
        return int(error)


if __name__ == "__main__":
    try:
        sys.exit(main())
    except (SourceError, OSError, ValueError, TypeError, KeyError) as exc:
        raise SystemExit(f"중단 · {exc}") from None
    except KeyboardInterrupt:
        raise SystemExit("중단 · 완료한 세션은 유지됩니다.") from None
