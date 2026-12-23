"""Dense frame-level 1D-TCN segmentation and automatic rep counter for bouts.

Lazily imported by ``train/run.py train-counter`` and ``count-bout`` so Step 1
commands remain pure Python standard library.
"""

from __future__ import annotations

import hashlib
import json
import math
from collections import Counter
from datetime import date
from pathlib import Path
from tempfile import NamedTemporaryFile

import numpy as np
import torch
import torch.nn as nn
import torch.nn.functional as F
from scipy.signal import find_peaks
from sklearn.model_selection import GroupKFold

COUNTER_PREPROCESS_VERSION = 2
TARGET_FPS = 15.0
POSE_FRAME_CHANNELS = 86
ACC_FRAME_CHANNELS = 6
ACC_MAX_GAP_SECS = 0.20
ACC_NEAREST_TOL_SECS = 0.10
ACC_BOUNDARY_TOL_SECS = 0.05
TRAIN_WINDOW_FRAMES = 240
DEFAULT_MIN_CLS_PROB = 0.40
DEFAULT_MIN_SEGMENT_CONF = 0.45
DEFAULT_FAST_CYCLIC_MAX_REP_SEC = 1.0
DEFAULT_FAST_CYCLIC_PEAK_RATIO = 0.65
REST_CLASS = "Rest"
LEFT_RIGHT_PAIRS = ((1, 2), (3, 4), (5, 6), (7, 8), (9, 10), (11, 12), (13, 14), (15, 16))


def _is_rest_label(label: str) -> bool:
    return str(label or "").strip().casefold() in ("rest", "휴식")


def _canonical_movement(label: str) -> str:
    cleaned = str(label or "").strip()
    return REST_CLASS if _is_rest_label(cleaned) else cleaned


def _label_fingerprint(pairs, *, feature_version: int = COUNTER_PREPROCESS_VERSION) -> str:
    items = sorted((str(rid), str(mov or "").strip()) for rid, mov in pairs)
    payload = {"feature_version": int(feature_version), "pairs": items}
    raw = json.dumps(payload, sort_keys=True, ensure_ascii=False, separators=(",", ":")).encode("utf-8")
    return hashlib.sha256(raw).hexdigest()


def _acc_valid_mask(t_grid: np.ndarray, ts: np.ndarray) -> np.ndarray:
    """Mark grid times supported by continuous sensor samples without bridging gaps."""
    valid = np.zeros((len(t_grid),), dtype=np.float32)
    n = len(ts)
    if n == 0:
        return valid
    t0, t1 = float(ts[0]), float(ts[-1])
    for k, tg in enumerate(t_grid):
        t_val = float(tg)
        if t_val < t0 - ACC_BOUNDARY_TOL_SECS or t_val > t1 + ACC_BOUNDARY_TOL_SECS:
            continue
        hi = int(np.searchsorted(ts, t_val, side="left"))
        if hi == 0:
            if abs(t0 - t_val) <= ACC_BOUNDARY_TOL_SECS:
                valid[k] = 1.0
        elif hi >= n:
            if abs(t_val - t1) <= ACC_BOUNDARY_TOL_SECS:
                valid[k] = 1.0
        else:
            lo = hi - 1
            gap = float(ts[hi]) - float(ts[lo])
            near_dt = min(abs(t_val - float(ts[lo])), abs(float(ts[hi]) - t_val))
            if gap <= ACC_MAX_GAP_SECS and near_dt <= ACC_NEAREST_TOL_SECS:
                valid[k] = 1.0
    return valid


def _in_owner_span(t_val: float, owner_start: float, owner_end: float, end_inclusive: bool) -> bool:
    if end_inclusive:
        return (owner_start - 1e-6) <= t_val <= (owner_end + 1e-6)
    return (owner_start - 1e-6) <= t_val < (owner_end - 1e-6)


def compute_bout_ownership(bouts: list[dict]) -> dict[str, tuple[float, float, bool]]:
    """Assign each original-media timestamp to exactly one bout window."""
    if not bouts:
        return {}
    entries = []
    for b in bouts:
        bid = str(b.get("id", ""))
        if not bid:
            continue
        s = float(b.get("owner_start_sec", b.get("start_sec", 0.0)))
        e = float(b.get("owner_end_sec", b.get("end_sec", s)))
        if e < s:
            s, e = float(b.get("start_sec", 0.0)), float(b.get("end_sec", 0.0))
        entries.append([s, e, bid])
    entries.sort(key=lambda x: (x[0], x[1], x[2]))
    for idx in range(len(entries) - 1):
        if entries[idx][1] > entries[idx + 1][0]:
            mid = 0.5 * (entries[idx + 1][0] + entries[idx][1])
            entries[idx][1] = mid
            entries[idx + 1][0] = mid
    result: dict[str, tuple[float, float, bool]] = {}
    for idx, (s, e, bid) in enumerate(entries):
        contiguous_next = idx + 1 < len(entries) and abs(e - entries[idx + 1][0]) <= 1e-4
        result[bid] = (round(s, 6), round(e, 6), not contiguous_next)
    return result


def _resolve_onnx_path(folder: Path, mode: str, meta: dict) -> Path | None:
    artifacts = meta.get("artifacts") if isinstance(meta.get("artifacts"), dict) else None
    if artifacts is not None and "onnx" in artifacts:
        name = str(artifacts.get("onnx") or "").strip()
        if not name:
            return None
        cand = folder / name
        return cand if cand.is_file() else None
    cand = folder / f"counter_{mode}.onnx"
    return cand if cand.is_file() else None


def _read_json(path: Path):
    return json.loads(path.read_text(encoding="utf-8")) if path.is_file() else {}


def _write_json(path: Path, payload) -> None:
    path.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
    with NamedTemporaryFile("w", encoding="utf-8", dir=path.parent, delete=False) as f:
        json.dump(payload, f, ensure_ascii=False, allow_nan=False, indent=2)
        tmp = Path(f.name)
    tmp.replace(path)


def resolve_device(device: str = "auto") -> torch.device:
    if device == "auto":
        return torch.device("mps" if torch.backends.mps.is_available() else "cpu")
    return torch.device(device)


def load_bout_tensors(
    bout: dict,
    data_dir: Path,
    pose_file: str,
    *,
    min_coverage: float = 0.2,
) -> dict | None:
    """Resample one bout's target-only pose sequence and 50Hz ACC onto TARGET_FPS."""
    if not pose_file:
        return None
    pose_path = Path(data_dir) / pose_file
    if not pose_path.is_file():
        return None
    with np.load(pose_path) as z:
        present = np.asarray(z["target_present"], dtype=bool)
        if len(present) < 2:
            return None
        kp_rel = np.asarray(z["keypoints_rel"], dtype=np.float32)
        frame_times = np.asarray(z["frame_times"], dtype=np.float32)
        if "core_offset_start" in z and "core_offset_end" in z:
            core_start = float(z["core_offset_start"])
            core_end = float(z["core_offset_end"])
        elif bout.get("core_offset_start") is not None and bout.get("core_offset_end") is not None:
            core_start = float(bout["core_offset_start"])
            core_end = float(bout["core_offset_end"])
        elif bout.get("start_sec") is not None and bout.get("end_sec") is not None and bout.get("clip_start_sec") is not None:
            cs_off = float(bout["clip_start_sec"])
            core_start = float(bout["start_sec"]) - cs_off
            core_end = float(bout["end_sec"]) - cs_off
        else:
            core_start = 0.0
            core_end = 0.0
    if core_end > core_start:
        cmask = (frame_times >= core_start - 1e-6) & (frame_times < core_end - 1e-6)
        if not np.any(cmask):
            cmask = (frame_times >= core_start - 1e-6) & (frame_times <= core_end + 1e-6)
        if not np.any(cmask):
            return None
        coverage = float(present[cmask].mean())
    else:
        coverage = float(present.mean())
    if not math.isfinite(coverage) or coverage < min_coverage:
        return None

    dur = float(frame_times[-1]) if len(frame_times) else 0.0
    if dur <= 0.0:
        dur = float(bout.get("clip_end_sec", 0.0)) - float(bout.get("clip_start_sec", 0.0))
    if not math.isfinite(dur) or dur < 0.5:
        return None

    t_grid = np.arange(0.0, dur + 1e-6, 1.0 / TARGET_FPS, dtype=np.float32)
    if len(t_grid) < 4:
        return None
    T_out = len(t_grid)
    T_in = len(frame_times)

    kp_grid = np.zeros((T_out, 17, 3), dtype=np.float32)
    pres_grid = np.zeros((T_out,), dtype=np.float32)
    for k, tg in enumerate(t_grid):
        hi = min(int(np.searchsorted(frame_times, tg, side="left")), T_in - 1)
        lo = max(0, hi - 1)
        near = lo if abs(float(frame_times[lo]) - float(tg)) <= abs(float(frame_times[hi]) - float(tg)) else hi
        pres_grid[k] = 1.0 if present[near] else 0.0
        if present[lo] and present[hi] and frame_times[hi] > frame_times[lo]:
            alpha = float((tg - frame_times[lo]) / (frame_times[hi] - frame_times[lo]))
            kp_grid[k] = (1.0 - alpha) * kp_rel[lo] + alpha * kp_rel[hi]
        elif present[near]:
            kp_grid[k] = kp_rel[near]

    kp_grid[:, :, :2] = np.clip(kp_grid[:, :, :2], -5.0, 5.0)
    kp_grid[:, :, 2] = np.clip(kp_grid[:, :, 2], 0.0, 1.0)
    kp_grid[pres_grid < 0.5] = 0.0

    vel_grid = np.zeros((T_out, 17, 2), dtype=np.float32)
    for k in range(1, T_out):
        if pres_grid[k] > 0.5 and pres_grid[k - 1] > 0.5:
            vel_grid[k] = np.clip(kp_grid[k, :, :2] - kp_grid[k - 1, :, :2], -5.0, 5.0)

    x_pose = np.zeros((POSE_FRAME_CHANNELS, T_out), dtype=np.float32)
    x_pose[:51] = kp_grid.reshape(T_out, 51).T
    x_pose[51:85] = vel_grid.reshape(T_out, 34).T
    x_pose[85] = pres_grid

    x_acc = np.zeros((ACC_FRAME_CHANNELS, T_out), dtype=np.float32)
    has_acc = 0.0
    acc_rel = bout.get("acc_file") or ""
    if acc_rel:
        acc_path = Path(data_dir) / acc_rel
        if acc_path.is_file():
            try:
                acc_doc = json.loads(acc_path.read_text(encoding="utf-8"))
                raw_samples = acc_doc.get("samples") if isinstance(acc_doc, dict) else None
                if isinstance(raw_samples, list) and len(raw_samples) >= 4:
                    arr = np.asarray(raw_samples, dtype=np.float32)
                    if arr.ndim == 2 and arr.shape[1] == 4 and np.all(np.isfinite(arr)):
                        arr = arr[np.argsort(arr[:, 0])]
                        ts = arr[:, 0]
                        valid = _acc_valid_mask(t_grid, ts)
                        if float(valid.mean()) >= 0.5:
                            ax_raw = np.clip(arr[:, 1], -8.0, 8.0)
                            ay_raw = np.clip(arr[:, 2], -8.0, 8.0)
                            az_raw = np.clip(arr[:, 3], -8.0, 8.0)
                            dyn_raw = np.sqrt(ax_raw * ax_raw + ay_raw * ay_raw + az_raw * az_raw) - 1.0

                            ax = np.interp(t_grid, ts, ax_raw).astype(np.float32)
                            ay = np.interp(t_grid, ts, ay_raw).astype(np.float32)
                            az = np.interp(t_grid, ts, az_raw).astype(np.float32)
                            dyn = (np.sqrt(ax * ax + ay * ay + az * az) - 1.0).astype(np.float32)

                            band_rms = np.zeros((T_out,), dtype=np.float32)
                            lo_idx = np.searchsorted(ts, t_grid - 0.10, side="left")
                            hi_idx = np.searchsorted(ts, t_grid + 0.10, side="right")
                            for k in range(T_out):
                                if valid[k] < 0.5:
                                    continue
                                i0, i1 = int(lo_idx[k]), int(hi_idx[k])
                                if i1 - i0 >= 2:
                                    band_rms[k] = float(np.std(dyn_raw[i0:i1]))

                            x_acc[0] = ax * valid
                            x_acc[1] = ay * valid
                            x_acc[2] = az * valid
                            x_acc[3] = dyn * valid
                            x_acc[4] = band_rms * valid
                            x_acc[5] = valid
                            has_acc = 1.0
            except (OSError, ValueError, TypeError):
                pass

    return {
        "x_pose": x_pose,
        "x_acc": x_acc,
        "has_acc": np.float32(has_acc),
        "frame_times": t_grid,
        "target_present": pres_grid,
        "duration": float(dur),
        "coverage": float(coverage),
    }


def resolve_bout_reps(bout: dict, session_rows: list[dict] | None = None) -> list[dict]:
    """Attach review decisions and relabeled movement names onto bout rep_events 1-to-1."""
    bout_id = bout.get("id", "")
    clip_start = float(bout.get("clip_start_sec", 0.0))
    rows_list = list(session_rows or ())

    def _row_orig_mov(row: dict) -> str:
        return _canonical_movement(row.get("original_movement", row.get("movement", "")))

    row_by_id: dict[str, int] = {}
    by_span: dict[tuple[float, float], list[int]] = {}
    for idx, row in enumerate(rows_list):
        rid = str(row.get("id") or "").strip()
        if rid and rid not in row_by_id:
            row_by_id[rid] = idx
        key = (round(float(row.get("start_sec", 0.0)), 2), round(float(row.get("end_sec", 0.0)), 2))
        by_span.setdefault(key, []).append(idx)

    valid_events = []
    span_event_counts: Counter[tuple[float, float]] = Counter()
    for ev_idx, ev in enumerate(bout.get("rep_events") or ()):
        s = float(ev.get("start_sec", 0.0))
        e = float(ev.get("end_sec", 0.0))
        if e <= s:
            continue
        ls = float(ev.get("local_start_sec", s - clip_start))
        le = float(ev.get("local_end_sec", e - clip_start))
        if le <= ls:
            continue
        ev_mov_raw = str(ev.get("movement", "")).strip()
        ev_mov = _canonical_movement(ev_mov_raw)
        span = (round(s, 2), round(e, 2))
        sample_id = str(ev.get("sample_id") or "").strip()
        valid_events.append((ev_idx, s, e, ls, le, ev_mov, span, sample_id))
        span_event_counts[span] += 1

    used_indices: set[int] = set()
    event_match: dict[int, tuple[int | None, bool]] = {}

    # Pass 1: exact sample_id binding (1-to-1).
    for ev_idx, _s, _e, _ls, _le, _ev_mov, _span, sample_id in valid_events:
        if sample_id and sample_id in row_by_id:
            r_idx = row_by_id[sample_id]
            if r_idx not in used_indices:
                event_match[ev_idx] = (r_idx, False)
                used_indices.add(r_idx)

    # Pass 2: deterministic (span, original_movement) 1-to-1 binding; defer when ambiguous.
    remaining = [ev for ev in valid_events if ev[0] not in event_match]
    remaining.sort(key=lambda item: (item[6], item[5], item[0]))
    for ev_idx, _s, _e, _ls, _le, ev_mov, span, _sample_id in remaining:
        avail = [i for i in by_span.get(span, ()) if i not in used_indices]
        mov_matches = [i for i in avail if _row_orig_mov(rows_list[i]) == ev_mov]
        match_idx: int | None = None
        ambiguous = False
        if len(mov_matches) == 1:
            match_idx = mov_matches[0]
        elif len(mov_matches) > 1:
            bout_matches = [i for i in mov_matches if bout_id and rows_list[i].get("bout_id") == bout_id]
            if len(bout_matches) == 1:
                match_idx = bout_matches[0]
            else:
                ambiguous = True
        elif span_event_counts[span] == 1 and len(avail) == 1 and "original_movement" not in rows_list[avail[0]]:
            # Legacy single relabeled row without original_movement metadata.
            match_idx = avail[0]
        if match_idx is not None:
            used_indices.add(match_idx)
        event_match[ev_idx] = (match_idx, ambiguous)

    resolved = []
    for ev_idx, s, e, ls, le, ev_mov, _span, _sample_id in valid_events:
        match_idx, ambiguous = event_match[ev_idx]
        match = rows_list[match_idx] if match_idx is not None else None
        decision = str(match.get("decision", "pending")) if match is not None else "pending"
        raw_orig_mov = str(match.get("original_movement", ev_mov)).strip() if match is not None else ev_mov
        movement = _canonical_movement(match.get("movement", ev_mov)) if match is not None else ev_mov
        resolved.append({
            "sample_id": str(match.get("id") or "") if match is not None else "",
            "movement": movement,
            "original_movement": _canonical_movement(raw_orig_mov),
            "decision": decision,
            "ambiguous": ambiguous,
            "start_sec": s,
            "end_sec": e,
            "local_start_sec": ls,
            "local_end_sec": le,
        })

    # N02 runtime recovery: fill overlapping rep rows omitted by older v2 bouts.json exports.
    bout_start = float(bout.get("start_sec", 0.0))
    bout_end = float(bout.get("end_sec", 0.0))
    if rows_list and bout_end > bout_start:
        seen_keys = {
            (round(r["start_sec"], 2), round(r["end_sec"], 2), _canonical_movement(r["original_movement"]))
            for r in resolved
        }
        grouped_unused: dict[tuple[float, float, str], list[dict]] = {}
        for idx, row in enumerate(rows_list):
            if idx in used_indices:
                continue
            if row.get("rest_source"):
                continue
            orig_mov = _row_orig_mov(row)
            if not orig_mov or _is_rest_label(orig_mov):
                continue
            rs = float(row.get("start_sec", 0.0))
            re_ = float(row.get("end_sec", 0.0))
            if re_ <= rs:
                continue
            if not (rs < bout_end - 1e-6 and re_ > bout_start + 1e-6):
                continue
            key = (round(rs, 2), round(re_, 2), orig_mov)
            if key in seen_keys:
                continue
            grouped_unused.setdefault(key, []).append(row)
        for key in sorted(grouped_unused):
            group = grouped_unused[key]
            amb = len(group) > 1
            for row in group:
                rs = float(row.get("start_sec", 0.0))
                re_ = float(row.get("end_sec", 0.0))
                ls = round(rs - clip_start, 4)
                le = round(re_ - clip_start, 4)
                if le <= ls:
                    continue
                orig_mov = key[2]
                resolved.append({
                    "sample_id": str(row.get("id") or ""),
                    "movement": _canonical_movement(row.get("movement", orig_mov)),
                    "original_movement": orig_mov,
                    "decision": "pending" if amb else str(row.get("decision", "pending")),
                    "ambiguous": amb,
                    "start_sec": rs,
                    "end_sec": re_,
                    "local_start_sec": ls,
                    "local_end_sec": le,
                })
            seen_keys.add(key)

    resolved.sort(key=lambda r: (r["local_start_sec"], r["local_end_sec"], r["original_movement"], r["movement"], r["sample_id"]))
    return resolved


def _rep_has_visible_supervision(
    rep: dict,
    t_grid: np.ndarray,
    present: np.ndarray,
    owner_local_start: float | None = None,
    owner_local_end: float | None = None,
    end_inclusive: bool = True,
    min_rep_vis_frac: float = 0.2,
    check_owner: bool = True,
    min_center_vis_frac: float = 0.50,
    check_center: bool = True,
) -> bool:
    ls = float(rep["local_start_sec"])
    le = float(rep["local_end_sec"])
    mid = 0.5 * (ls + le)
    if owner_local_start is not None and owner_local_end is not None:
        if check_owner and not _in_owner_span(mid, owner_local_start, owner_local_end, end_inclusive):
            return False
        if end_inclusive:
            owned = (t_grid >= owner_local_start - 1e-6) & (t_grid <= owner_local_end + 1e-6)
        else:
            owned = (t_grid >= owner_local_start - 1e-6) & (t_grid < owner_local_end - 1e-6)
    else:
        owned = np.ones((len(t_grid),), dtype=bool)
    inside = (t_grid >= ls) & (t_grid <= le) & owned
    n_in = int(inside.sum())
    if n_in == 0:
        return False
    vis_mask = present > 0.5
    n_vis = int((inside & vis_mask).sum())
    if n_vis < 1 or (n_vis / n_in) < min_rep_vis_frac:
        return False
    if not check_center:
        return True
    sigma = float(np.clip(0.18 * (le - ls), 0.08, 0.30))
    g = np.exp(-0.5 * ((t_grid - mid) / sigma) ** 2).astype(np.float32)
    g_in = g * ((t_grid >= ls - 0.1) & (t_grid <= le + 0.1) & owned)
    total_g = float(g_in.sum())
    if total_g <= 1e-6:
        return False
    vis_g = float((g_in * vis_mask).sum())
    owned_vis = owned & vis_mask
    vis_peak = float(g[owned_vis].max()) if np.any(owned_vis) else 0.0
    return (vis_g / total_g) >= min_center_vis_frac and vis_peak >= 0.50


def build_bout_targets(
    t_grid: np.ndarray,
    present: np.ndarray,
    reps: list[dict],
    class_to_idx: dict[str, int],
    *,
    owner_local_start: float | None = None,
    owner_local_end: float | None = None,
    end_inclusive: bool = True,
) -> dict:
    """Build dense per-frame class, peak heatmap, and normalized density targets."""
    T = len(t_grid)
    cls_target = np.zeros((T,), dtype=np.int64)
    owned = np.ones((T,), dtype=bool)
    if owner_local_start is not None and owner_local_end is not None:
        if end_inclusive:
            owned = (t_grid >= owner_local_start - 1e-6) & (t_grid <= owner_local_end + 1e-6)
        else:
            owned = (t_grid >= owner_local_start - 1e-6) & (t_grid < owner_local_end - 1e-6)
    cls_mask = ((present > 0.5) & owned).astype(np.float32)
    peak_target = np.zeros((T,), dtype=np.float32)
    density_target = np.zeros((T,), dtype=np.float32)
    count_mask = ((present > 0.5) & owned).astype(np.float32)

    active_reps = []
    masked_spans: list[np.ndarray] = []
    accepted_non_owned: list[tuple[dict, np.ndarray, str]] = []
    accepted_owned: list[tuple[dict, np.ndarray, str]] = []
    for rep in reps:
        ls = float(rep["local_start_sec"])
        le = float(rep["local_end_sec"])
        mid = 0.5 * (ls + le)
        inside = (t_grid >= ls) & (t_grid <= le) & owned
        if not np.any(inside) and not (owner_local_start is None or owner_local_end is None) and not _in_owner_span(mid, owner_local_start, owner_local_end, end_inclusive):
            continue
        is_owned_rep = (
            owner_local_start is None
            or owner_local_end is None
            or _in_owner_span(mid, owner_local_start, owner_local_end, end_inclusive)
        )
        mov = _canonical_movement(rep.get("movement", ""))
        dec = rep.get("decision", "pending")
        if rep.get("ambiguous") is True or dec == "reject" or mov not in class_to_idx or mov == REST_CLASS:
            masked_spans.append(inside)
            continue
        if not _rep_has_visible_supervision(
            rep, t_grid, present, owner_local_start, owner_local_end, end_inclusive,
            check_owner=is_owned_rep,
            check_center=is_owned_rep,
        ):
            masked_spans.append(inside)
            continue
        if not is_owned_rep:
            accepted_non_owned.append((rep, inside, mov))
        else:
            accepted_owned.append((rep, inside, mov))

    # Apply masks first so co-located rejected/unsupported/ambiguous candidates never erase valid accepted reps;
    # apply non-owned overlapping reps last so boundary straddling reps keep count_mask=0 to avoid double counting.
    for inside in masked_spans:
        cls_mask[inside] = 0.0
        count_mask[inside] = 0.0
    vis_all = present > 0.5
    for rep, inside, mov in accepted_owned:
        active_reps.append(rep)
        ls = float(rep["local_start_sec"])
        le = float(rep["local_end_sec"])
        mid = 0.5 * (ls + le)
        cls_target[inside] = class_to_idx[mov]
        vis_in = inside & vis_all
        cls_mask[vis_in] = 1.0
        count_mask[vis_in] = 1.0
        sigma = float(np.clip(0.18 * (le - ls), 0.08, 0.30))
        g = np.exp(-0.5 * ((t_grid - mid) / sigma) ** 2).astype(np.float32)
        peak_target = np.maximum(peak_target, g * owned.astype(np.float32))
        g_in = g * ((t_grid >= ls - 0.1) & (t_grid <= le + 0.1) & owned)
        vis_g_in = g_in * vis_all.astype(np.float32)
        vis_total = float(vis_g_in.sum())
        if vis_total > 1e-6:
            density_target += vis_g_in / vis_total
    for rep, inside, mov in accepted_non_owned:
        active_reps.append(rep)
        cls_target[inside] = class_to_idx[mov]
        cls_mask[inside & vis_all] = 1.0
        count_mask[inside] = 0.0

    # Mask narrow inter-rep gaps of the same movement so classifier stays stable.
    active_reps.sort(key=lambda r: (r["local_start_sec"], r["local_end_sec"]))
    for prev_r, cur_r in zip(active_reps, active_reps[1:]):
        if prev_r["movement"] == cur_r["movement"]:
            gap = float(cur_r["local_start_sec"]) - float(prev_r["local_end_sec"])
            if 0.0 < gap <= 0.35:
                gap_mask = (t_grid > float(prev_r["local_end_sec"])) & (t_grid < float(cur_r["local_start_sec"]))
                cls_mask[gap_mask] = 0.0

    return {
        "cls_target": cls_target,
        "cls_mask": cls_mask,
        "peak_target": peak_target,
        "density_target": density_target,
        "count_mask": count_mask,
    }


def augment_bout_window(
    x_pose: np.ndarray,
    x_acc: np.ndarray,
    has_acc: float,
    rng: np.random.Generator,
    *,
    modality_dropout: float = 0.25,
    flip_prob: float = 0.5,
) -> tuple[np.ndarray, np.ndarray, float]:
    """Apply pose mirroring, jitter, joint dropout, and ACC modality dropout."""
    xp = x_pose.copy()
    xa = x_acc.copy()
    ha = float(has_acc)
    T = xp.shape[1]
    present = xp[85:86]

    if rng.random() < flip_prob:
        rel = xp[:51].reshape(17, 3, T)
        rel[:, 0, :] = -rel[:, 0, :]
        for l_idx, r_idx in LEFT_RIGHT_PAIRS:
            tmp = rel[l_idx].copy()
            rel[l_idx] = rel[r_idx]
            rel[r_idx] = tmp
        vel = xp[51:85].reshape(17, 2, T)
        vel[:, 0, :] = -vel[:, 0, :]
        for l_idx, r_idx in LEFT_RIGHT_PAIRS:
            tmp = vel[l_idx].copy()
            vel[l_idx] = vel[r_idx]
            vel[r_idx] = tmp

    rel = xp[:51].reshape(17, 3, T)
    vis = (rel[:, 2, :] > 0.0) & (present > 0.5)
    jitter = rng.normal(0.0, 0.015, size=(17, 2, T)).astype(np.float32)
    rel[:, :2, :] += jitter * vis[:, None, :]
    drop = rng.random((17, T)) < 0.05
    rel[:, 2, :][drop] = 0.0

    if ha > 0.5:
        if rng.random() < modality_dropout:
            xa.fill(0.0)
            ha = 0.0
        else:
            valid = xa[5:6]
            noise = rng.normal(0.0, 0.02, size=(5, T)).astype(np.float32)
            xa[:5] += noise * valid

    return xp, xa, ha


class _TCNBlock(nn.Module):
    def __init__(self, channels: int, dilation: int, dropout: float = 0.2):
        super().__init__()
        self.conv1 = nn.Conv1d(channels, channels, kernel_size=3, padding=dilation, dilation=dilation)
        self.norm1 = nn.GroupNorm(8, channels)
        self.act1 = nn.GELU()
        self.drop = nn.Dropout(dropout)
        self.conv2 = nn.Conv1d(channels, channels, kernel_size=3, padding=dilation, dilation=dilation)
        self.norm2 = nn.GroupNorm(8, channels)
        self.act2 = nn.GELU()

    def forward(self, x: torch.Tensor) -> torch.Tensor:
        out = self.drop(self.act1(self.norm1(self.conv1(x))))
        out = self.norm2(self.conv2(out))
        return self.act2(out + x)


class BoutCounterNet(nn.Module):
    """Multi-task dilated 1D-TCN for dense segmentation, peak detection, and density counting."""

    def __init__(
        self,
        num_classes: int,
        pose_mean: np.ndarray | None = None,
        pose_std: np.ndarray | None = None,
        acc_mean: np.ndarray | None = None,
        acc_std: np.ndarray | None = None,
    ):
        super().__init__()
        pm = np.zeros((1, POSE_FRAME_CHANNELS, 1), dtype=np.float32) if pose_mean is None else np.asarray(pose_mean, dtype=np.float32).reshape(1, POSE_FRAME_CHANNELS, 1)
        ps = np.ones((1, POSE_FRAME_CHANNELS, 1), dtype=np.float32) if pose_std is None else np.asarray(pose_std, dtype=np.float32).reshape(1, POSE_FRAME_CHANNELS, 1)
        am = np.zeros((1, ACC_FRAME_CHANNELS, 1), dtype=np.float32) if acc_mean is None else np.asarray(acc_mean, dtype=np.float32).reshape(1, ACC_FRAME_CHANNELS, 1)
        asd = np.ones((1, ACC_FRAME_CHANNELS, 1), dtype=np.float32) if acc_std is None else np.asarray(acc_std, dtype=np.float32).reshape(1, ACC_FRAME_CHANNELS, 1)

        self.register_buffer("pose_mean", torch.from_numpy(pm))
        self.register_buffer("pose_std", torch.from_numpy(ps))
        self.register_buffer("acc_mean", torch.from_numpy(am))
        self.register_buffer("acc_std", torch.from_numpy(asd))

        self.pose_stem = nn.Sequential(
            nn.Conv1d(POSE_FRAME_CHANNELS, 96, kernel_size=3, padding=1),
            nn.GroupNorm(8, 96),
            nn.GELU(),
        )
        self.pose_tcn = nn.Sequential(
            _TCNBlock(96, dilation=1, dropout=0.2),
            _TCNBlock(96, dilation=2, dropout=0.2),
            _TCNBlock(96, dilation=4, dropout=0.2),
            _TCNBlock(96, dilation=8, dropout=0.2),
            _TCNBlock(96, dilation=16, dropout=0.2),
        )

        self.acc_stem = nn.Sequential(
            nn.Conv1d(ACC_FRAME_CHANNELS, 32, kernel_size=3, padding=1),
            nn.GroupNorm(8, 32),
            nn.GELU(),
        )
        self.acc_tcn = nn.Sequential(
            _TCNBlock(32, dilation=1, dropout=0.15),
            _TCNBlock(32, dilation=2, dropout=0.15),
            _TCNBlock(32, dilation=4, dropout=0.15),
            _TCNBlock(32, dilation=8, dropout=0.15),
        )

        self.fusion = nn.Sequential(
            nn.Conv1d(96 + 32 + 1, 96, kernel_size=3, padding=1),
            nn.GroupNorm(8, 96),
            nn.GELU(),
            nn.Dropout(0.2),
        )
        self.cls_head = nn.Conv1d(96, num_classes, kernel_size=1)
        self.peak_head = nn.Conv1d(96, 1, kernel_size=1)
        self.density_head = nn.Conv1d(96, 1, kernel_size=1)

    def forward(
        self,
        x_pose: torch.Tensor,
        x_acc: torch.Tensor,
        has_acc: torch.Tensor,
    ) -> tuple[torch.Tensor, torch.Tensor, torch.Tensor]:
        xp = (x_pose - self.pose_mean) / self.pose_std
        xa = (x_acc - self.acc_mean) / self.acc_std

        hp = self.pose_tcn(self.pose_stem(xp))
        ha = self.acc_tcn(self.acc_stem(xa))
        gate = has_acc.reshape(-1, 1, 1)
        ha_gated = ha * gate
        # Multiply against a dynamic ones tensor so TorchScript ONNX keeps time axis dynamic.
        gate_ch = torch.ones_like(hp[:, :1, :]) * gate

        fused = self.fusion(torch.cat([hp, ha_gated, gate_ch], dim=1))
        cls_logits = self.cls_head(fused)
        peak_logits = self.peak_head(fused)
        density = F.softplus(self.density_head(fused))
        return cls_logits, peak_logits, density


def _compute_bout_norm_stats(
    items: list[dict],
) -> tuple[np.ndarray, np.ndarray, np.ndarray, np.ndarray]:
    pose_cat = np.concatenate([it["tensors"]["x_pose"] for it in items], axis=1)
    pose_mean = pose_cat.mean(axis=1).reshape(1, POSE_FRAME_CHANNELS, 1).astype(np.float32)
    pose_std = pose_cat.std(axis=1).reshape(1, POSE_FRAME_CHANNELS, 1).astype(np.float32)
    pose_std = np.where(pose_std < 1e-4, 1.0, pose_std).astype(np.float32)
    pose_mean[0, 85, 0] = 0.0
    pose_std[0, 85, 0] = 1.0

    acc_list = [it["tensors"]["x_acc"] for it in items if float(it["tensors"]["has_acc"]) > 0.5]
    acc_mean = np.zeros((1, ACC_FRAME_CHANNELS, 1), dtype=np.float32)
    acc_std = np.ones((1, ACC_FRAME_CHANNELS, 1), dtype=np.float32)
    if acc_list:
        acc_cat = np.concatenate(acc_list, axis=1)
        acc_mean = acc_cat.mean(axis=1).reshape(1, ACC_FRAME_CHANNELS, 1).astype(np.float32)
        acc_std = acc_cat.std(axis=1).reshape(1, ACC_FRAME_CHANNELS, 1).astype(np.float32)
        acc_std = np.where(acc_std < 1e-4, 1.0, acc_std).astype(np.float32)
        acc_mean[0, 5, 0] = 0.0
        acc_std[0, 5, 0] = 1.0
    return pose_mean, pose_std, acc_mean, acc_std


def _compute_frame_class_weights(items: list[dict], num_classes: int) -> torch.Tensor:
    counts = np.zeros((num_classes,), dtype=np.float64)
    for it in items:
        tg = it["targets"]
        valid = tg["cls_mask"] > 0.5
        if np.any(valid):
            counts += np.bincount(tg["cls_target"][valid], minlength=num_classes)
    weights = np.zeros((num_classes,), dtype=np.float32)
    if num_classes > 1:
        ex_counts = counts[1:]
        pos_ex = ex_counts > 0
        if np.any(pos_ex):
            ex_w = np.zeros_like(ex_counts, dtype=np.float32)
            ex_w[pos_ex] = 1.0 / np.sqrt(ex_counts[pos_ex])
            ex_w[pos_ex] /= ex_w[pos_ex].mean()
            ex_w[pos_ex] = np.clip(ex_w[pos_ex], 0.4, 3.0)
            weights[1:] = ex_w
    if counts[0] > 0:
        # Keep Rest near neutral weight so long bouts do not suppress it to 0.25.
        weights[0] = 0.85
    return torch.from_numpy(weights)


def _compute_bout_sampling_counts(items: list[dict], num_classes: int) -> list[int]:
    if not items:
        return []
    bout_freq = np.zeros((num_classes,), dtype=np.float64)
    present_per_bout: list[set[int]] = []
    for it in items:
        tg = it["targets"]
        valid_ex = (tg["cls_mask"] > 0.5) & (tg["cls_target"] > 0)
        present_cls = {int(c) for c in np.unique(tg["cls_target"][valid_ex])} if np.any(valid_ex) else set()
        present_per_bout.append(present_cls)
        for c in present_cls:
            if 0 < c < num_classes:
                bout_freq[c] += 1.0

    raws: list[float] = []
    for it, present_cls in zip(items, present_per_bout):
        T = int(it["tensors"]["x_pose"].shape[1])
        rarity = max((1.0 / math.sqrt(bout_freq[c]) for c in present_cls if bout_freq[c] > 0.0), default=0.5)
        len_factor = min(2.0, max(1.0, math.sqrt(T / float(TRAIN_WINDOW_FRAMES))))
        raws.append(rarity * len_factor)
    mean_raw = sum(raws) / float(len(raws))
    if mean_raw <= 0.0:
        return [1] * len(items)
    return [max(1, min(4, int(round(1.5 * r / mean_raw)))) for r in raws]


def _sample_window(
    it: dict,
    rng: np.random.Generator,
    *,
    active_bias: float = 0.7,
) -> tuple[np.ndarray, ...]:
    t = it["tensors"]
    tg = it["targets"]
    xp = t["x_pose"]
    xa = t["x_acc"]
    ha = float(t["has_acc"])
    T = xp.shape[1]

    if T >= TRAIN_WINDOW_FRAMES:
        if T == TRAIN_WINDOW_FRAMES:
            start = 0
        else:
            active_idx = np.flatnonzero((tg["cls_target"] > 0) & (tg["cls_mask"] > 0.5))
            if len(active_idx) > 0 and rng.random() < active_bias:
                anchor = int(rng.choice(active_idx))
                lo = max(0, anchor - TRAIN_WINDOW_FRAMES + 1)
                hi = min(anchor, T - TRAIN_WINDOW_FRAMES)
                start = int(rng.integers(lo, hi + 1))
            else:
                start = int(rng.integers(0, T - TRAIN_WINDOW_FRAMES + 1))
        sl = slice(start, start + TRAIN_WINDOW_FRAMES)
        wp = xp[:, sl]
        wa = xa[:, sl]
        w_cls = tg["cls_target"][sl]
        w_cm = tg["cls_mask"][sl]
        w_peak = tg["peak_target"][sl]
        w_dens = tg["density_target"][sl]
        w_cntm = tg["count_mask"][sl]
    else:
        wp = np.zeros((POSE_FRAME_CHANNELS, TRAIN_WINDOW_FRAMES), dtype=np.float32)
        wa = np.zeros((ACC_FRAME_CHANNELS, TRAIN_WINDOW_FRAMES), dtype=np.float32)
        w_cls = np.zeros((TRAIN_WINDOW_FRAMES,), dtype=np.int64)
        w_cm = np.zeros((TRAIN_WINDOW_FRAMES,), dtype=np.float32)
        w_peak = np.zeros((TRAIN_WINDOW_FRAMES,), dtype=np.float32)
        w_dens = np.zeros((TRAIN_WINDOW_FRAMES,), dtype=np.float32)
        w_cntm = np.zeros((TRAIN_WINDOW_FRAMES,), dtype=np.float32)
        wp[:, :T] = xp
        wa[:, :T] = xa
        w_cls[:T] = tg["cls_target"]
        w_cm[:T] = tg["cls_mask"]
        w_peak[:T] = tg["peak_target"]
        w_dens[:T] = tg["density_target"]
        w_cntm[:T] = tg["count_mask"]

    wp, wa, ha = augment_bout_window(wp, wa, ha, rng)
    return wp, wa, ha, w_cls, w_cm, w_peak, w_dens, w_cntm


def _fit_counter_fold(
    items: list[dict],
    num_classes: int,
    *,
    epochs: int,
    batch_size: int,
    lr: float,
    device: torch.device,
    seed: int,
) -> BoutCounterNet:
    torch.manual_seed(seed)
    rng = np.random.default_rng(seed)

    pm, ps, am, asd = _compute_bout_norm_stats(items)
    model = BoutCounterNet(num_classes, pm, ps, am, asd).to(device)
    class_weights = _compute_frame_class_weights(items, num_classes).to(device)
    optimizer = torch.optim.AdamW(model.parameters(), lr=lr, weight_decay=1e-2)
    scheduler = torch.optim.lr_scheduler.CosineAnnealingLR(optimizer, T_max=max(1, epochs))

    win_indices = []
    for i, reps in enumerate(_compute_bout_sampling_counts(items, len(class_weights))):
        win_indices.extend([i] * reps)
    win_arr = np.asarray(win_indices, dtype=np.int64)
    bs = max(1, min(batch_size, len(win_arr)))

    model.train()
    for _ in range(epochs):
        perm = rng.permutation(win_arr)
        for start in range(0, len(perm), bs):
            idxs = perm[start:start + bs]
            samples = [_sample_window(items[int(i)], rng) for i in idxs]
            tp = torch.from_numpy(np.stack([s[0] for s in samples], axis=0)).to(device)
            ta = torch.from_numpy(np.stack([s[1] for s in samples], axis=0)).to(device)
            th = torch.from_numpy(np.asarray([s[2] for s in samples], dtype=np.float32)).to(device)
            t_cls = torch.from_numpy(np.stack([s[3] for s in samples], axis=0)).to(device)
            t_cm = torch.from_numpy(np.stack([s[4] for s in samples], axis=0)).to(device)
            t_peak = torch.from_numpy(np.stack([s[5] for s in samples], axis=0)).to(device)
            t_dens = torch.from_numpy(np.stack([s[6] for s in samples], axis=0)).to(device)
            t_cntm = torch.from_numpy(np.stack([s[7] for s in samples], axis=0)).to(device)

            optimizer.zero_grad(set_to_none=True)
            cls_logits, peak_logits, density = model(tp, ta, th)

            loss_total = cls_logits.sum() * 0.0
            cm_sum = t_cm.sum()
            if float(cm_sum.item()) > 0.0:
                ce_raw = F.cross_entropy(
                    cls_logits, t_cls,
                    reduction="none", label_smoothing=0.05,
                )
                frame_weights = class_weights[t_cls] * t_cm
                loss_cls = (ce_raw * frame_weights).sum() / frame_weights.sum().clamp_min(1e-6)
                loss_total = loss_total + loss_cls

            cntm_sum = t_cntm.sum()
            if float(cntm_sum.item()) > 0.0:
                p_log = peak_logits.squeeze(1)
                p_bce = F.binary_cross_entropy_with_logits(p_log, t_peak, reduction="none")
                p_weight = 1.0 + 4.0 * t_peak
                loss_peak = (p_bce * p_weight * t_cntm).sum() / (p_weight * t_cntm).sum().clamp_min(1.0)

                dens = density.squeeze(1)
                d_l1 = F.smooth_l1_loss(dens, t_dens, reduction="none")
                loss_dens_frame = (d_l1 * t_cntm).sum() / cntm_sum.clamp_min(1.0)

                pred_sum = (dens * t_cntm).sum(dim=1)
                true_sum = (t_dens * t_cntm).sum(dim=1)
                loss_dens_cnt = F.smooth_l1_loss(pred_sum, true_sum)
                loss_total = loss_total + loss_peak + 10.0 * loss_dens_frame + 0.25 * loss_dens_cnt

            loss_total.backward()
            torch.nn.utils.clip_grad_norm_(model.parameters(), 2.0)
            optimizer.step()
        scheduler.step()

    model.eval()
    return model


def _predict_bout_arrays(
    model: BoutCounterNet,
    x_pose: np.ndarray,
    x_acc: np.ndarray,
    has_acc: float,
    device: torch.device,
) -> tuple[np.ndarray, np.ndarray, np.ndarray]:
    model.eval()
    with torch.no_grad():
        tp = torch.from_numpy(x_pose[None, ...]).to(device)
        ta = torch.from_numpy(x_acc[None, ...]).to(device)
        th = torch.from_numpy(np.asarray([float(has_acc)], dtype=np.float32)).to(device)
        cls_logits, peak_logits, density = model(tp, ta, th)
        return (
            cls_logits[0].cpu().numpy(),
            peak_logits[0, 0].cpu().numpy(),
            density[0, 0].cpu().numpy(),
        )


def _masked_box_smooth_1d(arr: np.ndarray, valid: np.ndarray, width: int) -> np.ndarray:
    arr_f = np.asarray(arr, dtype=np.float32)
    valid_b = np.asarray(valid, dtype=bool)
    masked = np.where(valid_b, arr_f, 0.0)
    if width <= 1 or len(arr_f) < width:
        return masked
    pad = width // 2
    kernel = np.ones((width,), dtype=np.float32)
    num = np.convolve(np.pad(masked, (pad, pad), mode="constant", constant_values=0.0), kernel, mode="valid")[:len(arr_f)]
    den = np.convolve(np.pad(valid_b.astype(np.float32), (pad, pad), mode="constant", constant_values=0.0), kernel, mode="valid")[:len(arr_f)]
    return np.where(valid_b & (den > 0.0), num / np.maximum(den, 1.0), 0.0).astype(np.float32)


def _masked_box_smooth_2d(arr: np.ndarray, valid: np.ndarray, width: int) -> np.ndarray:
    arr_f = np.asarray(arr, dtype=np.float32)
    if width <= 1 or arr_f.shape[1] < width:
        valid_b = np.asarray(valid, dtype=bool)
        return np.where(valid_b[None, :], arr_f, 0.0).astype(np.float32)
    return np.stack([_masked_box_smooth_1d(arr_f[c], valid, width) for c in range(arr_f.shape[0])], axis=0)


def _density_quantile_indices(
    dens_arr: np.ndarray,
    valid_mask: np.ndarray,
    count: int,
) -> list[int]:
    """Place ``count`` rep indices at half-integer cumulative density quantiles on valid frames."""
    if count <= 0:
        return []
    valid_pos = np.flatnonzero(valid_mask)
    if len(valid_pos) == 0:
        return []
    masked_dens = np.where(valid_mask, np.maximum(dens_arr.astype(np.float64), 0.0), 0.0)
    cum = np.cumsum(masked_dens, dtype=np.float64)
    total_mass = float(cum[-1])
    if total_mass <= 1e-6:
        return []
    out: list[int] = []
    n = len(masked_dens)
    for k in range(count):
        target_m = (k + 0.5) * total_mass / float(count)
        idx = int(np.searchsorted(cum, target_m, side="left"))
        idx = min(max(idx, 0), n - 1)
        if not valid_mask[idx]:
            pos_i = int(np.searchsorted(valid_pos, idx))
            cands = []
            if pos_i > 0:
                cands.append(int(valid_pos[pos_i - 1]))
            if pos_i < len(valid_pos):
                cands.append(int(valid_pos[pos_i]))
            idx = min(cands, key=lambda j: abs(j - idx))
        out.append(idx)
    return out


def decode_bout_predictions(
    cls_logits: np.ndarray,
    peak_logits: np.ndarray,
    density: np.ndarray,
    frame_times: np.ndarray,
    target_present: np.ndarray,
    classes: list[str],
    median_rep_sec: dict[str, float],
    *,
    peak_threshold: float = 0.35,
    peak_prominence: float = 0.15,
    min_cls_prob: float = DEFAULT_MIN_CLS_PROB,
    min_segment_conf: float = DEFAULT_MIN_SEGMENT_CONF,
    fast_cyclic_max_rep_sec: float = DEFAULT_FAST_CYCLIC_MAX_REP_SEC,
    fast_cyclic_peak_ratio: float = DEFAULT_FAST_CYCLIC_PEAK_RATIO,
    owner_local_start: float | None = None,
    owner_local_end: float | None = None,
    end_inclusive: bool = True,
) -> dict:
    """Decode frame-level logits/peaks/density into movement segments and rep counts."""
    T = len(frame_times)
    if T == 0:
        return {"segments": [], "totals_by_movement": {}, "total_reps": 0, "density_total_reps": 0.0, "timeline_fps": TARGET_FPS}

    present_mask = np.asarray(target_present, dtype=np.float32) >= 0.5
    shifted = cls_logits - cls_logits.max(axis=0, keepdims=True)
    probs = np.exp(shifted)
    probs /= np.maximum(probs.sum(axis=0, keepdims=True), 1e-8)
    probs_s = _masked_box_smooth_2d(probs.astype(np.float32), present_mask, 5)

    peak_p = 1.0 / (1.0 + np.exp(-np.clip(peak_logits.astype(np.float32), -20.0, 20.0)))
    peak_p = np.where(present_mask, peak_p, 0.0)
    dens = np.where(present_mask, np.maximum(density.astype(np.float32), 0.0), 0.0)

    has_owner = owner_local_start is not None and owner_local_end is not None
    if has_owner:
        if end_inclusive:
            owned_mask = (frame_times >= owner_local_start - 1e-6) & (frame_times <= owner_local_end + 1e-6)
        else:
            owned_mask = (frame_times >= owner_local_start - 1e-6) & (frame_times < owner_local_end - 1e-6)
    else:
        owned_mask = np.ones((T,), dtype=bool)

    labels = probs_s.argmax(axis=0).astype(np.int64)
    best_prob = probs_s[labels, np.arange(T)]
    labels[(labels > 0) & (best_prob < min_cls_prob)] = 0
    labels[target_present < 0.5] = 0

    # Run-length encode frame labels.
    runs: list[list] = []
    cur_c, cur_s = int(labels[0]), 0
    for t in range(1, T):
        c = int(labels[t])
        if c != cur_c:
            runs.append([cur_c, cur_s, t])
            cur_c, cur_s = c, t
    runs.append([cur_c, cur_s, T])

    min_frames = max(2, int(round(0.35 * TARGET_FPS)))
    # Merge short Rest gaps flanked by identical exercise movements.
    merged: list[list] = []
    for run in runs:
        if (
            len(merged) >= 2
            and merged[-1][0] == 0
            and (merged[-1][2] - merged[-1][1]) < min_frames
            and merged[-2][0] == run[0]
            and run[0] != 0
        ):
            merged.pop()
            merged[-1][2] = run[2]
        else:
            merged.append(run)

    # Drop isolated very short non-Rest glitches.
    filtered: list[list] = []
    for c, s_i, e_i in merged:
        if c != 0 and (e_i - s_i) < min_frames:
            continue
        if filtered and filtered[-1][0] == c:
            filtered[-1][2] = e_i
        else:
            filtered.append([c, s_i, e_i])

    segments = []
    totals: dict[str, int] = {}
    total_reps = 0
    density_total = 0.0
    dt_step = 1.0 / TARGET_FPS
    for c, s_i, e_i in filtered:
        if c == 0 or _is_rest_label(classes[c]):
            continue
        mov = classes[c]
        ref_dur = float(median_rep_sec.get(mov, 1.5))
        min_dist = max(3, int(round(0.45 * ref_dur * TARGET_FPS)))
        # Only valid (target detected & above min_cls_prob) frames may supply peaks or density.
        valid_seg = (
            present_mask[s_i:e_i]
            & (probs_s[c, s_i:e_i] >= min_cls_prob)
            & (probs[c, s_i:e_i] >= min_cls_prob)
        )
        if not np.any(valid_seg):
            continue
        seg_peak = _masked_box_smooth_1d(peak_p[s_i:e_i], valid_seg, 3)
        # Pad 1 zero on both ends so boundary/single-rep peaks are detected cleanly.
        padded_peak = np.pad(seg_peak, (1, 1), mode="constant", constant_values=0.0)
        peaks, _ = find_peaks(padded_peak, height=peak_threshold, prominence=peak_prominence, distance=min_dist)
        peak_idxs = [
            int(p - 1) for p in peaks
            if 0 <= (p - 1) < len(seg_peak)
            and bool(valid_seg[int(p - 1)])
            and (not has_owner or _in_owner_span(float(frame_times[s_i + int(p - 1)]), owner_local_start, owner_local_end, end_inclusive))
        ]
        seg_owned = owned_mask[s_i:e_i]
        valid_owned = seg_owned & valid_seg
        if has_owner and not np.any(valid_owned) and not peak_idxs:
            continue
        dens_arr = np.where(valid_owned, dens[s_i:e_i], 0.0)
        dens_sum = float(dens_arr.sum())
        dens_reps = round(dens_sum, 2)
        if not peak_idxs and dens_reps < 0.5:
            continue
        rep_times = [round(float(frame_times[s_i + idx]), 3) for idx in peak_idxs]
        end_t = float(frame_times[e_i - 1]) + dt_step
        conf_vals = probs_s[c, s_i:e_i][valid_owned] if np.any(valid_owned) else probs_s[c, s_i:e_i][valid_seg]
        conf = round(float(conf_vals.mean()), 4)
        if conf < min_segment_conf:
            continue
        if (
            0.0 < ref_dur < fast_cyclic_max_rep_sec
            and dens_sum >= 1.5
            and len(peak_idxs) < fast_cyclic_peak_ratio * dens_sum
            and np.any(valid_owned)
        ):
            weighted_peak = float((dens_arr * peak_p[s_i:e_i]).sum() / dens_sum)
            if weighted_peak >= peak_threshold:
                valid_dur = float(np.count_nonzero(valid_owned)) / TARGET_FPS
                max_phys = max(len(peak_idxs), int(math.ceil(valid_dur / max(0.25, 0.45 * ref_dur))))
                target_cnt = min(max(len(peak_idxs), int(round(dens_sum))), max_phys)
                q_idxs = _density_quantile_indices(dens_arr, valid_owned, target_cnt)
                if q_idxs:
                    rep_times = [round(float(frame_times[s_i + idx]), 3) for idx in q_idxs]
        rep_cnt = len(rep_times)
        segments.append({
            "movement": mov,
            "start_sec": round(float(frame_times[s_i]), 3),
            "end_sec": round(end_t, 3),
            "reps": rep_cnt,
            "density_reps": dens_reps,
            "rep_times": rep_times,
            "confidence": conf,
        })
        totals[mov] = totals.get(mov, 0) + rep_cnt
        total_reps += rep_cnt
        density_total += dens_reps

    return {
        "segments": segments,
        "totals_by_movement": dict(sorted(totals.items())),
        "total_reps": total_reps,
        "density_total_reps": round(density_total, 2),
        "timeline_fps": TARGET_FPS,
    }


def _match_peak_times(
    true_times: list[float],
    pred_times: list[float],
    tolerance: float,
) -> int:
    used = set()
    hits = 0
    for tt in sorted(true_times):
        best_j, best_dt = None, float("inf")
        for j, pt in enumerate(pred_times):
            if j in used:
                continue
            dt = abs(pt - tt)
            if dt <= tolerance and dt < best_dt:
                best_dt = dt
                best_j = j
        if best_j is not None:
            used.add(best_j)
            hits += 1
    return hits


def evaluate_bout_prediction(
    decoded: dict,
    true_reps: list[dict],
    cls_true: np.ndarray,
    cls_pred: np.ndarray,
    cls_mask: np.ndarray,
    classes: list[str],
    median_rep_sec: dict[str, float],
    *,
    owner_local_start: float | None = None,
    owner_local_end: float | None = None,
    end_inclusive: bool = True,
    frame_times: np.ndarray | None = None,
    target_present: np.ndarray | None = None,
) -> dict:
    """Evaluate frame segmentation, bout rep MAE, peak timing match, and masked FP split."""
    has_owner = owner_local_start is not None and owner_local_end is not None
    active_true = []
    rejected_spans: list[tuple[float, float]] = []
    unsupported_spans: list[tuple[float, float]] = []
    occluded_spans: list[tuple[float, float]] = []

    def _span_for_mask(ls_v: float, le_v: float) -> tuple[float, float] | None:
        if has_owner:
            ov_s = max(ls_v, float(owner_local_start))
            ov_e = min(le_v, float(owner_local_end))
            return (ov_s, ov_e) if ov_e > ov_s + 1e-6 else None
        return (ls_v, le_v)

    for r in true_reps:
        ls = float(r["local_start_sec"])
        le = float(r["local_end_sec"])
        mid = 0.5 * (ls + le)
        mov = _canonical_movement(r.get("movement", ""))
        dec = r.get("decision")
        if r.get("ambiguous") is True or dec == "reject" or (mov not in ("", REST_CLASS) and mov not in classes):
            sp = _span_for_mask(ls, le)
            if sp is not None:
                if r.get("ambiguous") is True or dec == "reject":
                    rejected_spans.append(sp)
                else:
                    unsupported_spans.append(sp)
            continue
        if has_owner and not _in_owner_span(mid, owner_local_start, owner_local_end, end_inclusive):
            continue
        if mov in ("", REST_CLASS):
            continue
        if frame_times is not None and target_present is not None:
            if not _rep_has_visible_supervision(
                r, frame_times, target_present, owner_local_start, owner_local_end, end_inclusive,
            ):
                sp = _span_for_mask(ls, le)
                if sp is not None:
                    occluded_spans.append(sp)
                continue
        active_true.append(r)
    true_by_mov: dict[str, list[float]] = {}
    active_spans_by_mov: dict[str, list[tuple[float, float]]] = {}
    for r in active_true:
        ls = float(r["local_start_sec"])
        le = float(r["local_end_sec"])
        mid = 0.5 * (ls + le)
        m_canon = _canonical_movement(r["movement"])
        true_by_mov.setdefault(m_canon, []).append(mid)
        active_spans_by_mov.setdefault(m_canon, []).append((ls, le))

    pred_by_mov: dict[str, list[float]] = {}
    sup_pred_by_mov: dict[str, list[float]] = {}
    fp_on_unsupported = 0
    fp_on_rejected = 0
    fp_on_occluded = 0
    fp_by_pred_mov: dict[str, int] = {}
    for seg in decoded.get("segments") or ():
        mov = seg["movement"]
        for pt in seg.get("rep_times") or ():
            pred_by_mov.setdefault(mov, []).append(pt)
            if any(ls - 1e-6 <= pt <= le + 1e-6 for ls, le in active_spans_by_mov.get(mov, ())):
                sup_pred_by_mov.setdefault(mov, []).append(pt)
            elif any(ls - 1e-6 <= pt <= le + 1e-6 for ls, le in unsupported_spans):
                fp_on_unsupported += 1
                fp_by_pred_mov[mov] = fp_by_pred_mov.get(mov, 0) + 1
            elif any(ls - 1e-6 <= pt <= le + 1e-6 for ls, le in rejected_spans):
                fp_on_rejected += 1
                fp_by_pred_mov[mov] = fp_by_pred_mov.get(mov, 0) + 1
            elif any(ls - 1e-6 <= pt <= le + 1e-6 for ls, le in occluded_spans):
                fp_on_occluded += 1
                fp_by_pred_mov[mov] = fp_by_pred_mov.get(mov, 0) + 1
            else:
                sup_pred_by_mov.setdefault(mov, []).append(pt)

    true_total = len(active_true)
    pred_total = int(decoded.get("total_reps", 0))
    abs_err = abs(pred_total - true_total)
    sup_pred_total = sum(len(v) for v in sup_pred_by_mov.values())
    sup_abs_err = abs(sup_pred_total - true_total)

    hits = 0
    pred_count_sum = 0
    true_count_sum = 0
    per_movement = {}
    for mov in sorted(set(true_by_mov) | set(pred_by_mov)):
        tt = true_by_mov.get(mov, [])
        pt = pred_by_mov.get(mov, [])
        tol = max(0.5, 0.55 * float(median_rep_sec.get(mov, 1.5)))
        m_hits = _match_peak_times(tt, pt, tol)
        hits += m_hits
        true_count_sum += len(tt)
        pred_count_sum += len(pt)
        per_movement[mov] = {
            "true_reps": len(tt),
            "pred_reps": len(pt),
            "abs_err": abs(len(pt) - len(tt)),
            "timing_hits": m_hits,
        }

    sup_hits = 0
    sup_pred_count_sum = 0
    sup_per_movement = {}
    for mov in sorted(set(true_by_mov) | set(sup_pred_by_mov)):
        tt = true_by_mov.get(mov, [])
        pt = sup_pred_by_mov.get(mov, [])
        tol = max(0.5, 0.55 * float(median_rep_sec.get(mov, 1.5)))
        m_hits = _match_peak_times(tt, pt, tol)
        sup_hits += m_hits
        sup_pred_count_sum += len(pt)
        sup_per_movement[mov] = {
            "true_reps": len(tt),
            "pred_reps": len(pt),
            "abs_err": abs(len(pt) - len(tt)),
            "timing_hits": m_hits,
        }

    valid = cls_mask > 0.5
    yt = [classes[int(v)] for v in cls_true[valid].tolist()]
    yp = [classes[int(v)] for v in cls_pred[valid].tolist()]
    return {
        "true_total": true_total,
        "pred_total": pred_total,
        "abs_err": abs_err,
        "exact": abs_err == 0,
        "within_1": abs_err <= 1,
        "timing_hits": hits,
        "timing_true": true_count_sum,
        "timing_pred": pred_count_sum,
        "per_movement": per_movement,
        "sup_pred_total": sup_pred_total,
        "sup_abs_err": sup_abs_err,
        "sup_within_1": sup_abs_err <= 1,
        "sup_timing_hits": sup_hits,
        "sup_timing_pred": sup_pred_count_sum,
        "sup_per_movement": sup_per_movement,
        "fp_on_unsupported": fp_on_unsupported,
        "fp_on_rejected": fp_on_rejected,
        "fp_on_occluded": fp_on_occluded,
        "fp_by_pred_mov": dict(sorted(fp_by_pred_mov.items())),
        "y_true": yt,
        "y_pred": yp,
    }


def _aggregate_bout_metrics(bout_evals: list[dict], classes: list[str]) -> dict:
    if not bout_evals:
        return {"evaluated": False, "bout_count": 0}
    n = len(bout_evals)
    y_true = [v for e in bout_evals for v in e["y_true"]]
    y_pred = [v for e in bout_evals for v in e["y_pred"]]
    frame_acc = (sum(1 for a, b in zip(y_true, y_pred) if a == b) / len(y_true)) if y_true else 0.0
    f1s = []
    for ci in sorted(set(y_true)):
        tp = sum(1 for a, b in zip(y_true, y_pred) if a == ci and b == ci)
        fp = sum(1 for a, b in zip(y_true, y_pred) if a != ci and b == ci)
        fn = sum(1 for a, b in zip(y_true, y_pred) if a == ci and b != ci)
        prec = tp / (tp + fp) if (tp + fp) else 0.0
        rec = tp / (tp + fn) if (tp + fn) else 0.0
        f1s.append((2 * prec * rec / (prec + rec)) if (prec + rec) else 0.0)
    frame_macro_f1 = (sum(f1s) / len(f1s)) if f1s else 0.0

    rep_mae = sum(e["abs_err"] for e in bout_evals) / n
    within_1 = sum(1 for e in bout_evals if e["within_1"]) / n
    hits = sum(e["timing_hits"] for e in bout_evals)
    t_true = sum(e["timing_true"] for e in bout_evals)
    t_pred = sum(e["timing_pred"] for e in bout_evals)
    t_prec = hits / t_pred if t_pred else 0.0
    t_rec = hits / t_true if t_true else 0.0
    t_f1 = (2 * t_prec * t_rec / (t_prec + t_rec)) if (t_prec + t_rec) else 0.0

    def _agg_per_mov(key: str) -> dict[str, dict]:
        agg_map: dict[str, dict] = {}
        for e in bout_evals:
            for mov, st in (e.get(key) or {}).items():
                agg = agg_map.setdefault(mov, {"true_reps": 0, "pred_reps": 0, "abs_err_sum": 0, "bouts": 0})
                agg["true_reps"] += st["true_reps"]
                agg["pred_reps"] += st["pred_reps"]
                agg["abs_err_sum"] += st["abs_err"]
                agg["bouts"] += 1
        return {
            mov: {
                "true_reps": agg["true_reps"],
                "pred_reps": agg["pred_reps"],
                "bout_mae": round(agg["abs_err_sum"] / agg["bouts"], 4),
            }
            for mov, agg in sorted(agg_map.items())
        }

    per_movement = _agg_per_mov("per_movement")
    sup_rep_mae = sum(e.get("sup_abs_err", e["abs_err"]) for e in bout_evals) / n
    sup_within_1 = sum(1 for e in bout_evals if e.get("sup_within_1", e["within_1"])) / n
    sup_hits = sum(e.get("sup_timing_hits", e["timing_hits"]) for e in bout_evals)
    sup_t_pred = sum(e.get("sup_timing_pred", e["timing_pred"]) for e in bout_evals)
    sup_prec = sup_hits / sup_t_pred if sup_t_pred else 0.0
    sup_rec = sup_hits / t_true if t_true else 0.0
    sup_f1 = (2 * sup_prec * sup_rec / (sup_prec + sup_rec)) if (sup_prec + sup_rec) else 0.0
    sup_per_movement = _agg_per_mov("sup_per_movement")

    fp_unsup = sum(int(e.get("fp_on_unsupported", 0)) for e in bout_evals)
    fp_rej = sum(int(e.get("fp_on_rejected", 0)) for e in bout_evals)
    fp_occ = sum(int(e.get("fp_on_occluded", 0)) for e in bout_evals)
    fp_by_mov: Counter[str] = Counter()
    for e in bout_evals:
        fp_by_mov.update(e.get("fp_by_pred_mov") or {})

    return {
        "evaluated": True,
        "bout_count": n,
        "frame_accuracy": round(frame_acc, 4),
        "frame_macro_f1": round(frame_macro_f1, 4),
        "rep_mae": round(rep_mae, 4),
        "within_1_rate": round(within_1, 4),
        "timing_f1": round(t_f1, 4),
        "per_movement": per_movement,
        "supported_only": {
            "rep_mae": round(sup_rep_mae, 4),
            "within_1_rate": round(sup_within_1, 4),
            "timing_f1": round(sup_f1, 4),
            "per_movement": sup_per_movement,
        },
        "masked_false_positives": {
            "total": fp_unsup + fp_rej + fp_occ,
            "on_unsupported": fp_unsup,
            "on_rejected": fp_rej,
            "on_occluded": fp_occ,
            "by_predicted_movement": dict(sorted(fp_by_mov.items())),
        },
    }


def _export_and_verify_counter_onnx(
    model: BoutCounterNet,
    tmp_path: Path,
    sample_pose: np.ndarray,
    sample_acc: np.ndarray,
    sample_has_acc: np.ndarray,
) -> float:
    import onnxruntime as ort

    cpu_model = model.to(torch.device("cpu")).eval()

    def _pad_or_slice(arr: np.ndarray, length: int) -> np.ndarray:
        if arr.shape[2] >= length:
            return arr[:, :, :length].astype(np.float32)
        pad_w = length - arr.shape[2]
        return np.pad(arr, ((0, 0), (0, 0), (0, pad_w)), mode="constant").astype(np.float32)

    xp_exp = torch.from_numpy(_pad_or_slice(sample_pose[:1], 60))
    xa_exp = torch.from_numpy(_pad_or_slice(sample_acc[:1], 60))
    xh_exp = torch.from_numpy(sample_has_acc[:1].astype(np.float32))

    tmp_path.unlink(missing_ok=True)
    torch.onnx.export(
        cpu_model,
        (xp_exp, xa_exp, xh_exp),
        str(tmp_path),
        opset_version=18,
        input_names=["x_pose", "x_acc", "has_acc"],
        output_names=["cls_logits", "peak_logits", "density"],
        dynamic_axes={
            "x_pose": {0: "batch", 2: "time"},
            "x_acc": {0: "batch", 2: "time"},
            "has_acc": {0: "batch"},
            "cls_logits": {0: "batch", 2: "time"},
            "peak_logits": {0: "batch", 2: "time"},
            "density": {0: "batch", 2: "time"},
        },
        dynamo=False,
    )
    sess = ort.InferenceSession(str(tmp_path), providers=["CPUExecutionProvider"])
    max_diff = 0.0
    for test_len in (45, 90):
        xp_np = _pad_or_slice(sample_pose[:1], test_len)
        xa_np = _pad_or_slice(sample_acc[:1], test_len)
        xh_np = sample_has_acc[:1].astype(np.float32)
        with torch.no_grad():
            ref = cpu_model(torch.from_numpy(xp_np), torch.from_numpy(xa_np), torch.from_numpy(xh_np))
        ort_out = sess.run(None, {"x_pose": xp_np, "x_acc": xa_np, "has_acc": xh_np})
        for r_t, o_np in zip(ref, ort_out):
            diff = float(np.max(np.abs(r_t.numpy() - o_np)))
            max_diff = max(max_diff, diff)
    if max_diff >= 1e-3:
        raise RuntimeError(f"ONNX 수치 오차 초과: max_abs_diff={max_diff:.6f}")
    return round(max_diff, 7)


def _owned_rep_in_bout(rep: dict, item: dict) -> bool:
    mid = 0.5 * (float(rep["local_start_sec"]) + float(rep["local_end_sec"]))
    return _in_owner_span(mid, item["owner_local_start"], item["owner_local_end"], item["end_inclusive"])


def _prepare_counter_train(
    raw_items: list[dict],
    allowed_dec: set[str],
    min_class_samples: int,
) -> tuple[list[dict], list[str], dict[str, float], dict[str, int], Counter[str], dict[str, int]]:
    rep_counts: Counter[str] = Counter()
    occluded_reps: Counter[str] = Counter()
    rep_durs: dict[str, list[float]] = {}
    for it in raw_items:
        t_grid = it["tensors"]["frame_times"]
        present = it["tensors"]["target_present"]
        for r in it["reps"]:
            if not _owned_rep_in_bout(r, it) or r.get("ambiguous") is True:
                continue
            mov = _canonical_movement(r.get("movement", ""))
            if r.get("decision") in allowed_dec and mov and mov != REST_CLASS:
                if not _rep_has_visible_supervision(
                    r, t_grid, present, it["owner_local_start"], it["owner_local_end"], it["end_inclusive"],
                ):
                    occluded_reps[mov] += 1
                    continue
                rep_counts[mov] += 1
                rep_durs.setdefault(mov, []).append(float(r["local_end_sec"]) - float(r["local_start_sec"]))

    rare_classes = {k: v for k, v in sorted(rep_counts.items()) if v < min_class_samples}
    exercises = sorted(k for k, v in rep_counts.items() if v >= min_class_samples)
    if not exercises:
        return [], [], {}, rare_classes, rep_counts, dict(sorted(occluded_reps.items()))

    classes = [REST_CLASS, *exercises]
    class_to_idx = {c: i for i, c in enumerate(classes)}
    median_rep_sec = {mov: round(float(np.median(rep_durs[mov])), 4) for mov in exercises}
    prepared = []
    for it in raw_items:
        t_grid = it["tensors"]["frame_times"]
        present = it["tensors"]["target_present"]
        has_eligible = any(
            _owned_rep_in_bout(r, it)
            and r.get("ambiguous") is not True
            and r.get("decision") in allowed_dec
            and _canonical_movement(r.get("movement", "")) in class_to_idx
            and _canonical_movement(r.get("movement", "")) != REST_CLASS
            and _rep_has_visible_supervision(
                r, t_grid, present, it["owner_local_start"], it["owner_local_end"], it["end_inclusive"],
            )
            for r in it["reps"]
        )
        if not has_eligible:
            continue
        targets = build_bout_targets(
            t_grid, present, it["reps"], class_to_idx,
            owner_local_start=it["owner_local_start"],
            owner_local_end=it["owner_local_end"],
            end_inclusive=it["end_inclusive"],
        )
        has_cls_sup = bool(np.any((targets["cls_target"] > 0) & (targets["cls_mask"] > 0.5)))
        has_cnt_sup = float((targets["density_target"] * targets["count_mask"]).sum()) > 1e-4
        if not (has_cls_sup and has_cnt_sup):
            continue
        prepared.append(dict(it, targets=targets))
    return prepared, classes, median_rep_sec, rare_classes, rep_counts, dict(sorted(occluded_reps.items()))


def _eval_fold_bouts(
    model: BoutCounterNet,
    eval_items: list[dict],
    classes: list[str],
    median_rep_sec: dict[str, float],
    device: torch.device,
) -> list[dict]:
    results = []
    for it in eval_items:
        t = it["tensors"]
        tg = it["targets"]
        cl, pl, dn = _predict_bout_arrays(model, t["x_pose"], t["x_acc"], float(t["has_acc"]), device)
        decoded = decode_bout_predictions(
            cl, pl, dn, t["frame_times"], t["target_present"], classes, median_rep_sec,
            owner_local_start=it["owner_local_start"],
            owner_local_end=it["owner_local_end"],
            end_inclusive=it["end_inclusive"],
        )
        cls_pred = cl.argmax(axis=0).astype(np.int64)
        results.append(evaluate_bout_prediction(
            decoded, it["reps"], tg["cls_target"], cls_pred, tg["cls_mask"], classes, median_rep_sec,
            owner_local_start=it["owner_local_start"],
            owner_local_end=it["owner_local_end"],
            end_inclusive=it["end_inclusive"],
            frame_times=t["frame_times"],
            target_present=t["target_present"],
        ))
    return results


def _prepare_eval_bouts(
    te_raw: list[dict],
    allowed_dec: set[str],
    classes: list[str],
) -> tuple[list[dict], int, Counter[str]]:
    class_to_idx = {c: i for i, c in enumerate(classes)}
    eval_items = []
    excluded_bouts = 0
    unsupported: Counter[str] = Counter()
    for it in te_raw:
        t_grid = it["tensors"]["frame_times"]
        present = it["tensors"]["target_present"]
        owned_active = [
            r for r in it["reps"]
            if _owned_rep_in_bout(r, it) and r.get("decision") in allowed_dec
            and _canonical_movement(r.get("movement", "")) not in ("", REST_CLASS)
            and _rep_has_visible_supervision(
                r, t_grid, present, it["owner_local_start"], it["owner_local_end"], it["end_inclusive"],
            )
        ]
        for r in owned_active:
            mov = _canonical_movement(r.get("movement", ""))
            if mov not in class_to_idx:
                unsupported[mov] += 1
        if not any(_canonical_movement(r.get("movement", "")) in class_to_idx for r in owned_active):
            excluded_bouts += 1
            continue
        targets = build_bout_targets(
            t_grid, present, it["reps"], class_to_idx,
            owner_local_start=it["owner_local_start"],
            owner_local_end=it["owner_local_end"],
            end_inclusive=it["end_inclusive"],
        )
        eval_items.append(dict(it, targets=targets))
    return eval_items, excluded_bouts, unsupported


def train_counter(
    rows: list[dict],
    data_dir: Path,
    catalog: dict,
    pose_bouts_by_sid: dict[str, dict],
    output_dir: Path,
    *,
    preview: bool = False,
    epochs: int = 40,
    batch_size: int = 16,
    lr: float = 1e-3,
    device: str = "auto",
    min_class_samples: int = 3,
    min_coverage: float = 0.2,
    seed: int = 42,
    export_onnx: bool = True,
) -> dict:
    """Train and cross-day evaluate the continuous bout segmenter and rep counter."""
    data_dir = Path(data_dir)
    mode = "preview" if preview else "reviewed"
    allowed_dec = {"accept", "pending"} if preview else {"accept"}
    rows_by_sid: dict[str, list[dict]] = {}
    for row in rows:
        rows_by_sid.setdefault(row["session_id"], []).append(row)

    raw_items = []
    skipped_no_pose = 0
    skipped_unreviewed = 0
    for sid in sorted(pose_bouts_by_sid):
        cat_item = catalog.get(sid)
        if not cat_item or cat_item.get("status") != "ready":
            continue
        day = str(cat_item.get("day", ""))
        if date.fromisoformat(day).isoformat() != day:
            raise ValueError(f"세션 날짜 형식이 올바르지 않습니다: {sid} {day}")
        bout_doc = _read_json(data_dir / "sessions" / sid / "bouts.json")
        bouts = list((bout_doc.get("bouts") if isinstance(bout_doc, dict) else None) or [])
        ownership = compute_bout_ownership(bouts)
        pose_map = pose_bouts_by_sid.get(sid) or {}
        sess_rows = rows_by_sid.get(sid, [])
        for bout in bouts:
            bid = bout.get("id", "")
            if not bid:
                continue
            reps = resolve_bout_reps(bout, sess_rows)
            if not preview:
                if any(r["decision"] == "pending" for r in reps) or not any(r["decision"] == "accept" for r in reps):
                    skipped_unreviewed += 1
                    continue
            else:
                if not any(r["decision"] in ("accept", "pending") for r in reps):
                    skipped_unreviewed += 1
                    continue
            pose_file = (pose_map.get(bid) or {}).get("pose_file", "")
            tensors = load_bout_tensors(bout, data_dir, pose_file, min_coverage=min_coverage)
            if tensors is None:
                skipped_no_pose += 1
                continue
            clip_start = float(bout.get("clip_start_sec", 0.0))
            own_s, own_e, end_inc = ownership.get(bid, (float(bout.get("start_sec", clip_start)), float(bout.get("end_sec", clip_start + tensors["duration"])), True))
            raw_items.append({
                "key": f"{sid}:{bid}",
                "session_id": sid,
                "bout_id": bid,
                "day": day,
                "bout": bout,
                "reps": reps,
                "tensors": tensors,
                "owner_local_start": round(own_s - clip_start, 6),
                "owner_local_end": round(own_e - clip_start, 6),
                "end_inclusive": end_inc,
            })

    raw_items.sort(key=lambda x: (x["day"], x["session_id"], x["bout_id"]))
    all_days = [it["day"] for it in raw_items]
    unique_days = sorted(set(all_days))
    torch_device = resolve_device(device)

    # Split FIRST before selecting classes or computing median_rep_sec (prevents validation leakage).
    latest_day = unique_days[-1] if unique_days else ""
    chrono_report: dict = {"day": latest_day, "evaluated": False}
    cv_report: dict = {"evaluated": False, "days": len(unique_days)}
    if len(unique_days) >= 2:
        tr_raw = [it for it in raw_items if it["day"] < latest_day]
        te_raw = [it for it in raw_items if it["day"] == latest_day]
        tr_items, tr_classes, tr_medians, _, _, _ = _prepare_counter_train(tr_raw, allowed_dec, min_class_samples)
        if not tr_items:
            chrono_report["reason"] = "학습 분할의 유효 운동이 1종 미만입니다."
        else:
            te_eval_items, excl_bouts, unsup = _prepare_eval_bouts(te_raw, allowed_dec, tr_classes)
            chrono_report["excluded_bouts"] = excl_bouts
            chrono_report["unsupported_movements"] = dict(sorted(unsup.items()))
            if not te_eval_items:
                chrono_report["reason"] = "이전 날짜와 최신 날짜에 공통으로 등장한 운동이 없습니다."
            else:
                c_model = _fit_counter_fold(
                    tr_items, len(tr_classes), epochs=epochs, batch_size=batch_size,
                    lr=lr, device=torch_device, seed=seed,
                )
                c_evals = _eval_fold_bouts(c_model, te_eval_items, tr_classes, tr_medians, torch_device)
                chrono_report.update(_aggregate_bout_metrics(c_evals, tr_classes))

        n_splits = min(5, len(unique_days))
        gkf = GroupKFold(n_splits=n_splits)
        oof_evals = []
        cv_excl_bouts = 0
        cv_unsup: Counter[str] = Counter()
        completed_folds = 0
        skipped_folds = 0
        skipped_fold_bouts = 0
        per_day: dict[str, dict] = {}
        for fold_i, (ftr, fte) in enumerate(gkf.split(np.arange(len(raw_items)), groups=all_days)):
            f_tr_raw = [raw_items[int(i)] for i in ftr]
            f_te_raw = [raw_items[int(i)] for i in fte]
            fold_days = sorted({it["day"] for it in f_te_raw})
            f_tr_items, f_classes, f_medians, _, _, _ = _prepare_counter_train(f_tr_raw, allowed_dec, min_class_samples)
            if not f_tr_items:
                cv_excl_bouts += len(f_te_raw)
                skipped_folds += 1
                skipped_fold_bouts += len(f_te_raw)
                for d in fold_days:
                    d_bouts = sum(1 for it in f_te_raw if it["day"] == d)
                    per_day[d] = {
                        "status": "skipped",
                        "reason": "학습 분할의 유효 운동이 1종 미만입니다.",
                        "bouts": d_bouts,
                        "evaluated_bouts": 0,
                        "excluded_bouts": d_bouts,
                    }
                continue
            f_te_items, f_excl, f_unsup = _prepare_eval_bouts(f_te_raw, allowed_dec, f_classes)
            cv_excl_bouts += f_excl
            cv_unsup.update(f_unsup)
            if not f_te_items:
                skipped_folds += 1
                skipped_fold_bouts += len(f_te_raw)
                for d in fold_days:
                    d_bouts = sum(1 for it in f_te_raw if it["day"] == d)
                    per_day[d] = {
                        "status": "skipped",
                        "reason": "겹치는 지원 운동이 없습니다.",
                        "bouts": d_bouts,
                        "evaluated_bouts": 0,
                        "excluded_bouts": d_bouts,
                    }
                continue
            f_model = _fit_counter_fold(
                f_tr_items, len(f_classes), epochs=epochs, batch_size=batch_size,
                lr=lr, device=torch_device, seed=seed + fold_i + 1,
            )
            oof_evals.extend(_eval_fold_bouts(f_model, f_te_items, f_classes, f_medians, torch_device))
            completed_folds += 1
            for d in fold_days:
                d_total = sum(1 for it in f_te_raw if it["day"] == d)
                d_eval = sum(1 for it in f_te_items if it["day"] == d)
                per_day[d] = {
                    "status": "evaluated" if d_eval > 0 else "skipped",
                    "reason": "" if d_eval > 0 else "겹치는 지원 운동이 없습니다.",
                    "bouts": d_total,
                    "evaluated_bouts": d_eval,
                    "excluded_bouts": max(0, d_total - d_eval),
                }
        cv_report["planned_folds"] = n_splits
        cv_report["folds"] = completed_folds
        cv_report["completed_folds"] = completed_folds
        cv_report["skipped_folds"] = skipped_folds
        cv_report["skipped_fold_bouts"] = skipped_fold_bouts
        cv_report["per_day"] = dict(sorted(per_day.items()))
        cv_report["excluded_bouts"] = cv_excl_bouts
        cv_report["unsupported_movements"] = dict(sorted(cv_unsup.items()))
        if oof_evals:
            cv_report.update(**_aggregate_bout_metrics(oof_evals, []))
        else:
            cv_report["reason"] = "날짜 간 겹치는 운동이 없어 교차 날짜 평가를 수행할 수 없습니다."
    else:
        chrono_report["reason"] = "최신일 평가를 위해 서로 다른 운동일이 2일 이상 필요합니다."
        cv_report["reason"] = "교차 날짜 평가를 위해 서로 다른 운동일이 2일 이상 필요합니다."

    # Compute final full-dataset classes and median_rep_sec only for final deployed model.
    items, classes, median_rep_sec, rare_classes, rep_counts, occluded_reps = _prepare_counter_train(
        raw_items, allowed_dec, min_class_samples,
    )
    summary = {
        "path": None,
        "selected_bouts": len(items),
        "skipped_no_pose": skipped_no_pose,
        "skipped_unreviewed": skipped_unreviewed,
        "skipped_rare_classes": rare_classes,
        "skipped_occluded_reps": occluded_reps,
        "classes": classes if len(classes) >= 2 else [],
        "evaluation": {},
    }
    if len(classes) < 2 or not items:
        occ_msg = f", 가림 제외 {occluded_reps}" if occluded_reps else ""
        print(
            f"연속 카운터 학습 보류 · 유효 운동 1종 미만"
            f" (포즈 미준비 {skipped_no_pose}구간, 미검수 제외 {skipped_unreviewed}구간, 소수 제외 {rare_classes}{occ_msg})"
        )
        return summary

    has_acc_cnt = sum(1 for it in items if float(it["tensors"]["has_acc"]) > 0.5)
    print(
        f"{'예비' if preview else '검수'} 연속 카운터 학습 · 구간 {len(items)}개 · 동작 {len(classes)}종(Rest 포함)"
        f" · 센서 {has_acc_cnt}/{len(items)} · device={torch_device}",
        flush=True,
    )

    evaluation = {
        "latest_day_holdout": chrono_report,
        "cross_day_group_kfold": cv_report,
        "skipped_no_pose": skipped_no_pose,
        "skipped_unreviewed": skipped_unreviewed,
        "skipped_rare_classes": rare_classes,
        "skipped_occluded_reps": occluded_reps,
    }
    if chrono_report["evaluated"]:
        fp_info = chrono_report.get("masked_false_positives") or {}
        sup_info = chrono_report.get("supported_only") or {}
        extra = (
            f" · 지원전용 MAE {sup_info['rep_mae']:.2f}/F1 {sup_info['timing_f1']:.3f} (마스킹오탐 {fp_info.get('total', 0)}회)"
            if fp_info.get("total", 0) > 0 else ""
        )
        print(
            f"최신일({latest_day}) 카운터 평가: 구간 {chrono_report['bout_count']}개"
            f" · rep MAE {chrono_report['rep_mae']:.2f} · ±1회 {chrono_report['within_1_rate']:.1%}"
            f" · 타이밍 F1 {chrono_report['timing_f1']:.3f} · 프레임 F1 {chrono_report['frame_macro_f1']:.3f}{extra}"
        )
    else:
        print(f"최신일({latest_day}) 카운터 평가 보류 · {chrono_report.get('reason', '')}")
    if cv_report["evaluated"]:
        fp_info = cv_report.get("masked_false_positives") or {}
        sup_info = cv_report.get("supported_only") or {}
        extra = (
            f" · 지원전용 MAE {sup_info['rep_mae']:.2f}/F1 {sup_info['timing_f1']:.3f} (마스킹오탐 {fp_info.get('total', 0)}회)"
            if fp_info.get("total", 0) > 0 else ""
        )
        fold_txt = (
            f"{cv_report['folds']}/{cv_report['planned_folds']}폴드, 보류 {cv_report['skipped_folds']}폴드"
            if cv_report.get("skipped_folds", 0) > 0
            else f"{cv_report['folds']}폴드"
        )
        print(
            f"교차 날짜({fold_txt}) 카운터 평가: 구간 {cv_report['bout_count']}개"
            f" · rep MAE {cv_report['rep_mae']:.2f} · ±1회 {cv_report['within_1_rate']:.1%}"
            f" · 타이밍 F1 {cv_report['timing_f1']:.3f} · 프레임 F1 {cv_report['frame_macro_f1']:.3f}{extra}"
        )

    final_model = _fit_counter_fold(
        items, len(classes), epochs=epochs, batch_size=batch_size,
        lr=lr, device=torch_device, seed=seed,
    )

    folder = Path(output_dir)
    folder.mkdir(parents=True, exist_ok=True, mode=0o700)
    pt_path = folder / f"counter_{mode}.pt"
    onnx_path = folder / f"counter_{mode}.onnx"
    meta_path = folder / f"counter_{mode}.json"

    by_session: dict[str, set[str]] = {}
    by_session_pairs: dict[str, list[tuple[str, str]]] = {}
    all_pairs: list[tuple[str, str]] = []
    for it in items:
        by_session.setdefault(it["session_id"], set()).add(it["bout_id"])
        for r in it["reps"]:
            if _owned_rep_in_bout(r, it) and r.get("decision") in allowed_dec and r.get("movement") in classes:
                pair = (f"{it['bout_id']}:{r['local_start_sec']:.2f}-{r['local_end_sec']:.2f}", r["movement"])
                by_session_pairs.setdefault(it["session_id"], []).append(pair)
                all_pairs.append(pair)
    trained_bout_ids = sorted(it["key"] for it in items)
    overall_fp = _label_fingerprint(all_pairs, feature_version=COUNTER_PREPROCESS_VERSION)
    trained_sessions = {
        sid: {
            "day": str(catalog[sid]["day"]),
            "count": len(bids),
            "bout_ids": sorted(bids),
            "label_fingerprint": _label_fingerprint(by_session_pairs.get(sid, ()), feature_version=COUNTER_PREPROCESS_VERSION),
        }
        for sid, bids in sorted(by_session.items())
    }
    class_counts = {
        c: (sum(1 for it in items if int(np.any(it["targets"]["cls_target"] == 0)) > 0) if c == REST_CLASS else int(rep_counts[c]))
        for c in classes
    }

    config = {
        "preprocess_version": COUNTER_PREPROCESS_VERSION,
        "target_fps": TARGET_FPS,
        "pose_channels": POSE_FRAME_CHANNELS,
        "acc_channels": ACC_FRAME_CHANNELS,
        "train_window_frames": TRAIN_WINDOW_FRAMES,
        "epochs": epochs,
        "batch_size": batch_size,
        "lr": lr,
        "min_class_samples": min_class_samples,
        "min_coverage": min_coverage,
        "min_cls_prob": DEFAULT_MIN_CLS_PROB,
        "min_segment_conf": DEFAULT_MIN_SEGMENT_CONF,
        "fast_cyclic_max_rep_sec": DEFAULT_FAST_CYCLIC_MAX_REP_SEC,
        "fast_cyclic_peak_ratio": DEFAULT_FAST_CYCLIC_PEAK_RATIO,
        "cls_loss": "sample_weighted_smoothed_ce",
        "balanced_sampling": True,
        "seed": seed,
    }

    # Build temp artifacts FIRST so export failure never leaves mixed model/metadata on disk.
    tmp_pt = None
    tmp_onnx = None
    onnx_max_diff = None
    onnx_file = ""
    try:
        if export_onnx:
            try:
                tmp_onnx = folder / f".counter_{mode}.tmp.onnx"
                ref_it = items[0]["tensors"]
                onnx_max_diff = _export_and_verify_counter_onnx(
                    final_model,
                    tmp_onnx,
                    ref_it["x_pose"][None, ...],
                    ref_it["x_acc"][None, ...],
                    np.asarray([float(ref_it["has_acc"])], dtype=np.float32),
                )
                onnx_file = onnx_path.name
            except ImportError:
                if tmp_onnx is not None:
                    tmp_onnx.unlink(missing_ok=True)
                tmp_onnx = None
                print("ONNX 패키지가 없어 .pt 모델만 저장했습니다.")

        with NamedTemporaryFile(dir=folder, suffix=".pt", delete=False) as f:
            tmp_pt = Path(f.name)
        cpu_state = {k: v.detach().cpu() for k, v in final_model.state_dict().items()}
        torch.save({"state_dict": cpu_state, "classes": classes, "config": config}, tmp_pt)
        tmp_pt.replace(pt_path)
        tmp_pt = None

        if tmp_onnx is not None and tmp_onnx.is_file():
            tmp_onnx.replace(onnx_path)
            tmp_onnx = None
            print(f"ONNX 내보내기 & 가변 길이 검증 완료 · {onnx_path} (max_diff={onnx_max_diff})")
        else:
            onnx_path.unlink(missing_ok=True)

        artifact = {
            "version": 1,
            "feature_version": COUNTER_PREPROCESS_VERSION,
            "label_fingerprint": overall_fp,
            "mode": mode,
            "algorithm": "bout_tcn_counter_v1",
            "classes": classes,
            "class_counts": class_counts,
            "median_rep_sec": median_rep_sec,
            "eval_holdout_day": latest_day,
            "trained_bout_ids": trained_bout_ids,
            "trained_sessions": trained_sessions,
            "evaluation": evaluation,
            "artifacts": {"pt": pt_path.name, "onnx": onnx_file},
            "onnx_max_diff": onnx_max_diff,
            "config": config,
        }
        _write_json(meta_path, artifact)
    finally:
        if tmp_pt is not None:
            tmp_pt.unlink(missing_ok=True)
        if tmp_onnx is not None:
            tmp_onnx.unlink(missing_ok=True)
    summary["path"] = str(meta_path)
    summary["evaluation"] = evaluation
    summary["onnx_max_diff"] = onnx_max_diff
    print(f"연속 카운터 모델 저장 완료 · {meta_path}")
    return summary


def is_compatible_model(meta: dict) -> bool:
    """Return True when a saved counter model matches the current feature schema and class contract."""
    if not isinstance(meta, dict):
        return False
    cfg = meta.get("config") if isinstance(meta.get("config"), dict) else {}
    classes = meta.get("classes")
    if not isinstance(classes, list) or len(classes) < 2:
        return False
    if classes[0] != REST_CLASS:
        return False
    if any(not isinstance(c, str) or not c.strip() or _is_rest_label(c) for c in classes[1:]):
        return False
    canon = [_canonical_movement(c) for c in classes]
    if len(set(canon)) != len(canon):
        return False
    return (
        meta.get("feature_version") == COUNTER_PREPROCESS_VERSION
        and cfg.get("preprocess_version") == COUNTER_PREPROCESS_VERSION
        and cfg.get("pose_channels") == POSE_FRAME_CHANNELS
        and cfg.get("acc_channels") == ACC_FRAME_CHANNELS
    )


def load_counter_runtime(
    model_dir: Path,
    *,
    preview: bool = False,
    use_onnx: bool = False,
) -> dict:
    """Load counter metadata and initialize Torch or ONNX runtime once for batch bout inference."""
    mode = "preview" if preview else "reviewed"
    folder = Path(model_dir)
    meta = _read_json(folder / f"counter_{mode}.json")
    if not meta or not meta.get("classes"):
        raise ValueError(f"먼저 연속 카운터 모델을 학습하세요: counter_{mode}.json 없음")
    if not is_compatible_model(meta):
        raw_cls = meta.get("classes") if isinstance(meta.get("classes"), list) else []
        if len(raw_cls) >= 2 and any(isinstance(c, str) and _is_rest_label(c) for c in raw_cls[1:]):
            raise ValueError(
                f"구버전 휴식 별칭 클래스가 포함된 연속 카운터 모델입니다 ({raw_cls}). "
                f"train-counter{' --preview' if preview else ''}로 재학습하세요."
            )
        raise ValueError(
            f"구버전 연속 카운터 모델입니다 (현재 v{COUNTER_PREPROCESS_VERSION}/{POSE_FRAME_CHANNELS}ch). "
            f"train-counter{' --preview' if preview else ''}로 재학습하세요."
        )
    classes = list(meta["classes"])
    if use_onnx:
        import onnxruntime as ort

        onnx_path = _resolve_onnx_path(folder, mode, meta)
        if onnx_path is None:
            raise ValueError("현재 모델 버전에 ONNX 파일이 없습니다. --no-onnx 없이 재학습하세요.")
        sess = ort.InferenceSession(str(onnx_path), providers=["CPUExecutionProvider"])
        return {"mode": mode, "meta": meta, "classes": classes, "backend": "onnx", "ort_sess": sess, "model": None}
    pt_name = (meta.get("artifacts") or {}).get("pt") or f"counter_{mode}.pt"
    ckpt = torch.load(folder / pt_name, map_location="cpu", weights_only=True)
    model = BoutCounterNet(len(classes))
    model.load_state_dict(ckpt["state_dict"])
    model.eval()
    return {"mode": mode, "meta": meta, "classes": classes, "backend": "torch", "ort_sess": None, "model": model}


def predict_bout(
    bout: dict,
    data_dir: Path,
    pose_file: str,
    model_dir: Path,
    *,
    session_id: str = "",
    preview: bool = False,
    use_onnx: bool = False,
    session_rows: list[dict] | None = None,
    owner_span: tuple[float, float, bool] | None = None,
    runtime: dict | None = None,
) -> dict:
    """Run dense segmentation and rep counting on one continuous bout."""
    rt = runtime if runtime is not None else load_counter_runtime(model_dir, preview=preview, use_onnx=use_onnx)
    meta = rt["meta"]
    classes = list(rt["classes"])
    backend = str(rt["backend"])
    cfg = meta.get("config") if isinstance(meta.get("config"), dict) else {}
    median_rep_sec = dict(meta.get("median_rep_sec") or {})
    min_cov = float(cfg.get("min_coverage", 0.2))
    min_cls_prob = float(cfg.get("min_cls_prob", DEFAULT_MIN_CLS_PROB))
    min_segment_conf = float(cfg.get("min_segment_conf", DEFAULT_MIN_SEGMENT_CONF))
    fast_cyclic_max_rep_sec = float(cfg.get("fast_cyclic_max_rep_sec", DEFAULT_FAST_CYCLIC_MAX_REP_SEC))
    fast_cyclic_peak_ratio = float(cfg.get("fast_cyclic_peak_ratio", DEFAULT_FAST_CYCLIC_PEAK_RATIO))
    tensors = load_bout_tensors(bout, data_dir, pose_file, min_coverage=min_cov)
    if tensors is None:
        raise ValueError("연속 구간 포즈 파일이 없거나 타겟 커버리지가 부족합니다.")

    xp = tensors["x_pose"][None, ...].astype(np.float32)
    xa = tensors["x_acc"][None, ...].astype(np.float32)
    xh = np.asarray([float(tensors["has_acc"])], dtype=np.float32)

    if backend == "onnx":
        cls_out, peak_out, dens_out = rt["ort_sess"].run(None, {"x_pose": xp, "x_acc": xa, "has_acc": xh})
        cl, pl, dn = cls_out[0], peak_out[0, 0], dens_out[0, 0]
    else:
        with torch.no_grad():
            cls_t, peak_t, dens_t = rt["model"](torch.from_numpy(xp), torch.from_numpy(xa), torch.from_numpy(xh))
        cl, pl, dn = cls_t[0].numpy(), peak_t[0, 0].numpy(), dens_t[0, 0].numpy()

    clip_start = float(bout.get("clip_start_sec", 0.0))
    if owner_span is not None:
        own_s, own_e, end_inc = owner_span
    elif "owner_start_sec" in bout and "owner_end_sec" in bout:
        own_s, own_e, end_inc = float(bout["owner_start_sec"]), float(bout["owner_end_sec"]), True
    else:
        own_s, own_e, end_inc = float(bout.get("start_sec", clip_start)), float(bout.get("end_sec", clip_start + tensors["duration"])), True
    own_ls = round(own_s - clip_start, 6)
    own_le = round(own_e - clip_start, 6)

    decoded = decode_bout_predictions(
        cl, pl, dn, tensors["frame_times"], tensors["target_present"], classes, median_rep_sec,
        min_cls_prob=min_cls_prob,
        min_segment_conf=min_segment_conf,
        fast_cyclic_max_rep_sec=fast_cyclic_max_rep_sec,
        fast_cyclic_peak_ratio=fast_cyclic_peak_ratio,
        owner_local_start=own_ls, owner_local_end=own_le, end_inclusive=end_inc,
    )
    resolved = resolve_bout_reps(bout, session_rows)
    auto_totals: dict[str, int] = {}
    accepted_totals: dict[str, int] = {}
    pending_reps = 0
    for r in resolved:
        mid = 0.5 * (float(r["local_start_sec"]) + float(r["local_end_sec"]))
        if not _in_owner_span(mid, own_ls, own_le, end_inc):
            continue
        dec = r.get("decision", "pending")
        if dec == "reject":
            continue
        orig_mov = _canonical_movement(r.get("original_movement", r.get("movement", "")))
        mov = _canonical_movement(r.get("movement", ""))
        if dec == "pending":
            if (orig_mov and orig_mov != REST_CLASS) or (mov and mov != REST_CLASS):
                pending_reps += 1
            if mov and mov != REST_CLASS:
                auto_totals[mov] = auto_totals.get(mov, 0) + 1
            continue
        if not mov or mov == REST_CLASS:
            continue
        auto_totals[mov] = auto_totals.get(mov, 0) + 1
        if dec == "accept":
            accepted_totals[mov] = accepted_totals.get(mov, 0) + 1

    raw_trained = meta.get("trained_bout_ids")
    has_provenance = isinstance(raw_trained, list) and len(raw_trained) > 0
    trained_ids = set(raw_trained) if has_provenance else set()
    key = f"{session_id}:{bout.get('id', '')}" if session_id else str(bout.get("id", ""))
    trained_state = ("trained" if key in trained_ids else "untrained") if has_provenance else "unknown"
    return {
        **decoded,
        "bout_id": bout.get("id", ""),
        "has_acc": bool(xh[0] > 0.5),
        "backend": backend,
        "trained_state": trained_state,
        "auto_totals": dict(sorted(auto_totals.items())),
        "auto_total_reps": sum(auto_totals.values()),
        "accepted_totals": dict(sorted(accepted_totals.items())),
        "accepted_total_reps": sum(accepted_totals.values()),
        "pending_reps": pending_reps,
        "review_complete": pending_reps == 0,
        "true_totals": dict(sorted(accepted_totals.items())),
        "true_total_reps": sum(accepted_totals.values()),
        "confirmed_records": list(bout.get("confirmed_records") or ()),
    }
