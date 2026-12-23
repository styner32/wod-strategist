"""Dual-stream 1D-TCN temporal classifier on target-only poses and 50Hz chest ACC.

Lazily imported by ``train/run.py train-temporal`` and ``predict-temporal`` so
Step 1 commands remain pure Python standard library.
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
from sklearn.model_selection import GroupKFold

PREPROCESS_VERSION = 2
PRED_CACHE_VERSION = 3
SEQ_LEN = 64
CORE_CONTEXT_MARGIN = 0.0
POSE_CHANNELS = 87
ACC_CHANNELS = 5
ACC_MAX_GAP_SECS = 0.20
ACC_NEAREST_TOL_SECS = 0.10
ACC_BOUNDARY_TOL_SECS = 0.05
LEFT_RIGHT_PAIRS = ((1, 2), (3, 4), (5, 6), (7, 8), (9, 10), (11, 12), (13, 14), (15, 16))


def _label_fingerprint(pairs, *, feature_version: int = PREPROCESS_VERSION) -> str:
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


def core_frame_mask(frame_times: np.ndarray, core_start: float, core_end: float) -> np.ndarray:
    """Select original frames in half-open [core_start, core_end); never fall back when explicit core is empty."""
    if len(frame_times) == 0:
        return np.zeros((0,), dtype=bool)
    if core_end > core_start:
        mask = (frame_times >= core_start - 1e-6) & (frame_times < core_end - 1e-6)
        if np.any(mask):
            return mask
        inc = (frame_times >= core_start - 1e-6) & (frame_times <= core_end + 1e-6)
        if np.any(inc):
            return inc
        return np.zeros((len(frame_times),), dtype=bool)
    return np.ones((len(frame_times),), dtype=bool)


def load_clip_tensors(
    row: dict,
    data_dir: Path,
    pose_file: str,
    min_coverage: float = 0.2,
) -> dict | None:
    """Resample one clip's target-only pose sequence and optional 50Hz ACC onto SEQ_LEN."""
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
        core_start = float(z["core_offset_start"]) if "core_offset_start" in z else float(row.get("core_offset_start", 0.0))
        core_end = float(z["core_offset_end"]) if "core_offset_end" in z else float(row.get("core_offset_end", row.get("seconds", 0.0)))

    clip_dur = float(frame_times[-1]) if len(frame_times) else 0.0
    if clip_dur <= 0.0:
        clip_dur = max(float(row.get("clip_end_sec", 0.0)) - float(row.get("clip_start_sec", 0.0)), float(row.get("seconds", 0.0)))
    if core_end > core_start:
        if core_start > clip_dur + 1e-6:
            return None
        win_start, win_end = core_start, core_end
    else:
        win_start, win_end = 0.0, max(clip_dur, 1e-3)
    if win_end <= win_start:
        return None

    cmask = core_frame_mask(frame_times, win_start, win_end)
    core_times = frame_times[cmask]
    core_present = present[cmask]
    core_kp = kp_rel[cmask]
    if len(core_times) < 2:
        return None
    expected_dur = win_end - win_start
    if len(frame_times) >= 2:
        dt_raw = float(np.median(np.diff(frame_times)))
        dt = dt_raw if (math.isfinite(dt_raw) and dt_raw > 0.0) else (1.0 / 30.0)
    else:
        dt = 1.0 / 30.0
    dt = max(1.0 / 60.0, min(dt, 0.25))
    tol = max(0.15, 2.5 * dt)
    lead_gap = max(0.0, float(core_times[0]) - win_start)
    trail_gap = max(0.0, win_end - (float(core_times[-1]) + dt))
    decoded_span = max(0.0, min(win_end, float(core_times[-1]) + dt) - max(win_start, float(core_times[0])))
    if (lead_gap > tol or trail_gap > tol) and decoded_span < 0.70 * expected_dur:
        return None
    core_cov = float(core_present.mean())
    if not math.isfinite(core_cov) or core_cov < min_coverage:
        return None

    t_grid = np.linspace(win_start, win_end, SEQ_LEN, endpoint=False, dtype=np.float32)
    T = len(core_times)
    kp_grid = np.zeros((SEQ_LEN, 17, 3), dtype=np.float32)
    pres_grid = np.zeros((SEQ_LEN,), dtype=np.float32)

    for k, tg in enumerate(t_grid):
        tg_f = float(tg)
        if tg_f < float(core_times[0]) - tol or tg_f > float(core_times[-1]) + tol:
            pres_grid[k] = 0.0
            continue
        if tg_f <= float(core_times[0]):
            pres_grid[k] = 1.0 if core_present[0] else 0.0
            if core_present[0]:
                kp_grid[k] = core_kp[0]
            continue
        if tg_f >= float(core_times[-1]):
            pres_grid[k] = 1.0 if core_present[-1] else 0.0
            if core_present[-1]:
                kp_grid[k] = core_kp[-1]
            continue
        hi = int(np.searchsorted(core_times, tg, side="left"))
        hi = min(hi, T - 1)
        lo = max(0, hi - 1)
        near = lo if abs(float(core_times[lo]) - tg_f) <= abs(float(core_times[hi]) - tg_f) else hi
        pres_grid[k] = 1.0 if core_present[near] else 0.0
        if core_present[lo] and core_present[hi] and core_times[hi] > core_times[lo]:
            alpha = float((tg - core_times[lo]) / (core_times[hi] - core_times[lo]))
            kp_grid[k] = (1.0 - alpha) * core_kp[lo] + alpha * core_kp[hi]
        elif core_present[near]:
            kp_grid[k] = core_kp[near]

    kp_grid[:, :, :2] = np.clip(kp_grid[:, :, :2], -5.0, 5.0)
    kp_grid[:, :, 2] = np.clip(kp_grid[:, :, 2], 0.0, 1.0)
    kp_grid[pres_grid < 0.5] = 0.0

    vel_grid = np.zeros((SEQ_LEN, 17, 2), dtype=np.float32)
    for k in range(1, SEQ_LEN):
        if pres_grid[k] > 0.5 and pres_grid[k - 1] > 0.5:
            vel_grid[k] = np.clip(kp_grid[k, :, :2] - kp_grid[k - 1, :, :2], -5.0, 5.0)

    core_dur_feat = np.full((SEQ_LEN,), math.log1p(max(0.0, core_end - core_start)), dtype=np.float32)

    x_pose = np.zeros((POSE_CHANNELS, SEQ_LEN), dtype=np.float32)
    x_pose[:51] = kp_grid.reshape(SEQ_LEN, 51).T
    x_pose[51:85] = vel_grid.reshape(SEQ_LEN, 34).T
    x_pose[85] = pres_grid
    x_pose[86] = core_dur_feat

    x_acc = np.zeros((ACC_CHANNELS, SEQ_LEN), dtype=np.float32)
    has_acc = 0.0
    acc_rel = row.get("acc_file") or ""
    if acc_rel:
        acc_path = Path(data_dir) / acc_rel
        if acc_path.is_file():
            try:
                acc_doc = json.loads(acc_path.read_text(encoding="utf-8"))
                raw_samples = acc_doc.get("samples") if isinstance(acc_doc, dict) else None
                if isinstance(raw_samples, list) and len(raw_samples) >= 4:
                    arr = np.asarray(raw_samples, dtype=np.float32)
                    if arr.ndim == 2 and arr.shape[1] == 4 and np.all(np.isfinite(arr)):
                        order = np.argsort(arr[:, 0])
                        arr = arr[order]
                        ts = arr[:, 0]
                        valid = _acc_valid_mask(t_grid, ts)
                        if float(valid.mean()) >= 0.5:
                            ax = np.clip(np.interp(t_grid, ts, arr[:, 1]), -8.0, 8.0).astype(np.float32)
                            ay = np.clip(np.interp(t_grid, ts, arr[:, 2]), -8.0, 8.0).astype(np.float32)
                            az = np.clip(np.interp(t_grid, ts, arr[:, 3]), -8.0, 8.0).astype(np.float32)
                            dyn = (np.sqrt(ax * ax + ay * ay + az * az) - 1.0).astype(np.float32)
                            x_acc[0] = ax * valid
                            x_acc[1] = ay * valid
                            x_acc[2] = az * valid
                            x_acc[3] = dyn * valid
                            x_acc[4] = valid
                            has_acc = 1.0
            except (OSError, ValueError, TypeError):
                pass

    return {"x_pose": x_pose, "x_acc": x_acc, "has_acc": np.float32(has_acc)}


def augment_sample(
    x_pose: np.ndarray,
    x_acc: np.ndarray,
    has_acc: float,
    rng: np.random.Generator,
    *,
    modality_dropout: float = 0.25,
    flip_prob: float = 0.5,
) -> tuple[np.ndarray, np.ndarray, float]:
    """Apply pose mirroring, tiny jitter, joint dropout, and ACC modality dropout."""
    xp = x_pose.copy()
    xa = x_acc.copy()
    ha = float(has_acc)
    present = xp[85:86]

    if rng.random() < flip_prob:
        rel = xp[:51].reshape(17, 3, SEQ_LEN)
        rel[:, 0, :] = -rel[:, 0, :]
        for l_idx, r_idx in LEFT_RIGHT_PAIRS:
            tmp = rel[l_idx].copy()
            rel[l_idx] = rel[r_idx]
            rel[r_idx] = tmp
        vel = xp[51:85].reshape(17, 2, SEQ_LEN)
        vel[:, 0, :] = -vel[:, 0, :]
        for l_idx, r_idx in LEFT_RIGHT_PAIRS:
            tmp = vel[l_idx].copy()
            vel[l_idx] = vel[r_idx]
            vel[r_idx] = tmp

    rel = xp[:51].reshape(17, 3, SEQ_LEN)
    vis = (rel[:, 2, :] > 0.0) & (present > 0.5)
    jitter = rng.normal(0.0, 0.015, size=(17, 2, SEQ_LEN)).astype(np.float32)
    rel[:, :2, :] += jitter * vis[:, None, :]
    drop = rng.random((17, SEQ_LEN)) < 0.05
    rel[:, 2, :][drop] = 0.0

    if ha > 0.5:
        if rng.random() < modality_dropout:
            xa.fill(0.0)
            ha = 0.0
        else:
            valid = xa[4:5]
            noise = rng.normal(0.0, 0.02, size=(4, SEQ_LEN)).astype(np.float32)
            xa[:4] += noise * valid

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


class TemporalMotionNet(nn.Module):
    """Lightweight dual-stream 1D-TCN with baked-in standardization buffers."""

    def __init__(
        self,
        num_classes: int,
        pose_mean: np.ndarray | None = None,
        pose_std: np.ndarray | None = None,
        acc_mean: np.ndarray | None = None,
        acc_std: np.ndarray | None = None,
    ):
        super().__init__()
        pm = np.zeros((1, POSE_CHANNELS, 1), dtype=np.float32) if pose_mean is None else np.asarray(pose_mean, dtype=np.float32).reshape(1, POSE_CHANNELS, 1)
        ps = np.ones((1, POSE_CHANNELS, 1), dtype=np.float32) if pose_std is None else np.asarray(pose_std, dtype=np.float32).reshape(1, POSE_CHANNELS, 1)
        am = np.zeros((1, ACC_CHANNELS, 1), dtype=np.float32) if acc_mean is None else np.asarray(acc_mean, dtype=np.float32).reshape(1, ACC_CHANNELS, 1)
        asd = np.ones((1, ACC_CHANNELS, 1), dtype=np.float32) if acc_std is None else np.asarray(acc_std, dtype=np.float32).reshape(1, ACC_CHANNELS, 1)

        self.register_buffer("pose_mean", torch.from_numpy(pm))
        self.register_buffer("pose_std", torch.from_numpy(ps))
        self.register_buffer("acc_mean", torch.from_numpy(am))
        self.register_buffer("acc_std", torch.from_numpy(asd))

        self.pose_stem = nn.Sequential(
            nn.Conv1d(POSE_CHANNELS, 96, kernel_size=3, padding=1),
            nn.GroupNorm(8, 96),
            nn.GELU(),
        )
        self.pose_tcn = nn.Sequential(
            _TCNBlock(96, dilation=1, dropout=0.2),
            _TCNBlock(96, dilation=2, dropout=0.2),
            _TCNBlock(96, dilation=4, dropout=0.2),
        )

        self.acc_stem = nn.Sequential(
            nn.Conv1d(ACC_CHANNELS, 32, kernel_size=3, padding=1),
            nn.GroupNorm(8, 32),
            nn.GELU(),
        )
        self.acc_tcn = nn.Sequential(
            _TCNBlock(32, dilation=1, dropout=0.15),
            _TCNBlock(32, dilation=2, dropout=0.15),
        )

        self.head = nn.Sequential(
            nn.LayerNorm(96 * 2 + 32 * 2 + 1),
            nn.Linear(96 * 2 + 32 * 2 + 1, 128),
            nn.GELU(),
            nn.Dropout(0.25),
            nn.Linear(128, num_classes),
        )

    def forward(self, x_pose: torch.Tensor, x_acc: torch.Tensor, has_acc: torch.Tensor) -> torch.Tensor:
        xp = (x_pose - self.pose_mean) / self.pose_std
        xa = (x_acc - self.acc_mean) / self.acc_std

        hp = self.pose_tcn(self.pose_stem(xp))
        pose_feat = torch.cat([hp.mean(dim=-1), hp.amax(dim=-1)], dim=-1)

        ha = self.acc_tcn(self.acc_stem(xa))
        gate = has_acc.reshape(-1, 1)
        acc_feat = torch.cat([ha.mean(dim=-1), ha.amax(dim=-1)], dim=-1) * gate

        fused = torch.cat([pose_feat, acc_feat, gate], dim=-1)
        return self.head(fused)


def _compute_norm_stats(
    x_pose: np.ndarray,
    x_acc: np.ndarray,
    has_acc: np.ndarray,
) -> tuple[np.ndarray, np.ndarray, np.ndarray, np.ndarray]:
    pose_mean = x_pose.mean(axis=(0, 2), keepdims=True).astype(np.float32)
    pose_std = x_pose.std(axis=(0, 2), keepdims=True).astype(np.float32)
    pose_std = np.where(pose_std < 1e-4, 1.0, pose_std).astype(np.float32)
    # Keep binary mask channel unscaled (86 is continuous log1p duration).
    pose_mean[0, 85, 0] = 0.0
    pose_std[0, 85, 0] = 1.0

    acc_mean = np.zeros((1, ACC_CHANNELS, 1), dtype=np.float32)
    acc_std = np.ones((1, ACC_CHANNELS, 1), dtype=np.float32)
    valid_rows = has_acc > 0.5
    if np.any(valid_rows):
        xa_sub = x_acc[valid_rows]
        acc_mean = xa_sub.mean(axis=(0, 2), keepdims=True).astype(np.float32)
        acc_std = xa_sub.std(axis=(0, 2), keepdims=True).astype(np.float32)
        acc_std = np.where(acc_std < 1e-4, 1.0, acc_std).astype(np.float32)
        acc_mean[0, 4, 0] = 0.0
        acc_std[0, 4, 0] = 1.0
    return pose_mean, pose_std, acc_mean, acc_std


def _compute_class_weights(y: np.ndarray, num_classes: int) -> torch.Tensor:
    counts = np.bincount(y, minlength=num_classes).astype(np.float32)
    weights = np.zeros((num_classes,), dtype=np.float32)
    pos = counts > 0
    weights[pos] = 1.0 / np.sqrt(counts[pos])
    if np.any(pos):
        weights[pos] /= weights[pos].mean()
    weights = np.clip(weights, 0.25, 4.0)
    return torch.from_numpy(weights)


def _sample_weighted_smoothed_ce(
    logits: torch.Tensor,
    targets: torch.Tensor,
    class_weights: torch.Tensor,
    *,
    label_smoothing: float = 0.05,
) -> torch.Tensor:
    """Apply class weights per sample outside label-smoothed CE so optimal confidence is class-invariant."""
    per_sample = F.cross_entropy(logits, targets, label_smoothing=label_smoothing, reduction="none")
    sample_w = class_weights[targets]
    return (per_sample * sample_w).sum() / sample_w.sum().clamp_min(1e-6)


def _classification_metrics(y_true: list[int], y_pred: list[int], classes: list[str]) -> dict:
    total = len(y_true)
    if total == 0:
        return {"scored": 0, "correct": 0, "accuracy": 0.0, "macro_f1": 0.0, "per_class": {}, "confusion_matrix": {}}
    correct = sum(1 for a, b in zip(y_true, y_pred) if a == b)
    per_class = {}
    f1s = []
    present_labels = sorted(set(y_true))
    for ci in present_labels:
        tp = sum(1 for a, b in zip(y_true, y_pred) if a == ci and b == ci)
        fp = sum(1 for a, b in zip(y_true, y_pred) if a != ci and b == ci)
        fn = sum(1 for a, b in zip(y_true, y_pred) if a == ci and b != ci)
        prec = tp / (tp + fp) if (tp + fp) else 0.0
        rec = tp / (tp + fn) if (tp + fn) else 0.0
        f1 = (2 * prec * rec / (prec + rec)) if (prec + rec) else 0.0
        per_class[classes[ci]] = {
            "precision": round(prec, 4),
            "recall": round(rec, 4),
            "f1": round(f1, 4),
            "support": tp + fn,
        }
        f1s.append(f1)
    cm: dict[str, dict[str, int]] = {}
    for a, b in zip(y_true, y_pred):
        row = cm.setdefault(classes[a], {})
        row[classes[b]] = row.get(classes[b], 0) + 1
    return {
        "scored": total,
        "correct": correct,
        "accuracy": round(correct / total, 4),
        "macro_f1": round(sum(f1s) / len(f1s), 4) if f1s else 0.0,
        "per_class": per_class,
        "confusion_matrix": cm,
    }


def _fit_fold(
    x_pose: np.ndarray,
    x_acc: np.ndarray,
    has_acc: np.ndarray,
    y: np.ndarray,
    num_classes: int,
    *,
    epochs: int,
    batch_size: int,
    lr: float,
    device: torch.device,
    seed: int,
) -> TemporalMotionNet:
    torch.manual_seed(seed)
    rng = np.random.default_rng(seed)

    pm, ps, am, asd = _compute_norm_stats(x_pose, x_acc, has_acc)
    model = TemporalMotionNet(num_classes, pm, ps, am, asd).to(device)
    class_weights = _compute_class_weights(y, num_classes).to(device)
    optimizer = torch.optim.AdamW(model.parameters(), lr=lr, weight_decay=1e-2)
    scheduler = torch.optim.lr_scheduler.CosineAnnealingLR(optimizer, T_max=max(1, epochs))

    n = len(y)
    bs = max(1, min(batch_size, n))
    model.train()
    for _ in range(epochs):
        perm = rng.permutation(n)
        for start in range(0, n, bs):
            idxs = perm[start:start + bs]
            bp = np.empty((len(idxs), POSE_CHANNELS, SEQ_LEN), dtype=np.float32)
            ba = np.empty((len(idxs), ACC_CHANNELS, SEQ_LEN), dtype=np.float32)
            bh = np.empty((len(idxs),), dtype=np.float32)
            for out_i, src_i in enumerate(idxs):
                xp, xa, ha = augment_sample(x_pose[src_i], x_acc[src_i], float(has_acc[src_i]), rng)
                bp[out_i] = xp
                ba[out_i] = xa
                bh[out_i] = ha
            tp = torch.from_numpy(bp).to(device)
            ta = torch.from_numpy(ba).to(device)
            th = torch.from_numpy(bh).to(device)
            ty = torch.from_numpy(y[idxs].astype(np.int64)).to(device)

            optimizer.zero_grad(set_to_none=True)
            logits = model(tp, ta, th)
            loss = _sample_weighted_smoothed_ce(logits, ty, class_weights, label_smoothing=0.05)
            loss.backward()
            torch.nn.utils.clip_grad_norm_(model.parameters(), 2.0)
            optimizer.step()
        scheduler.step()

    model.eval()
    return model


def _predict_batch(
    model: TemporalMotionNet,
    x_pose: np.ndarray,
    x_acc: np.ndarray,
    has_acc: np.ndarray,
    device: torch.device,
) -> np.ndarray:
    model.eval()
    with torch.no_grad():
        tp = torch.from_numpy(x_pose).to(device)
        ta = torch.from_numpy(x_acc).to(device)
        th = torch.from_numpy(has_acc).to(device)
        logits = model(tp, ta, th)
        return logits.cpu().numpy()


def _evaluate_metadata_baseline(
    train_entries: list[tuple[dict, dict]],
    test_entries: list[tuple[dict, dict]],
    classes: list[str],
) -> tuple[list[int], dict]:
    """Nearest-centroid baseline using only [log1p(core_dur), mean(present), has_acc]."""
    class_to_idx = {c: i for i, c in enumerate(classes)}

    def _feat(t: dict) -> np.ndarray:
        return np.array(
            [float(t["x_pose"][86, 0]), float(t["x_pose"][85].mean()), float(t["has_acc"])],
            dtype=np.float32,
        )

    x_tr = np.stack([_feat(t) for _, t in train_entries], axis=0)
    y_tr = np.asarray([class_to_idx[str(r["movement"]).strip()] for r, _ in train_entries], dtype=np.int64)
    mu = x_tr.mean(axis=0, keepdims=True)
    sd = np.where(x_tr.std(axis=0, keepdims=True) < 1e-4, 1.0, x_tr.std(axis=0, keepdims=True))
    z_tr = (x_tr - mu) / sd
    present_cls = sorted(set(y_tr.tolist()))
    centroids = np.stack([z_tr[y_tr == ci].mean(axis=0) for ci in present_cls], axis=0)

    x_te = np.stack([_feat(t) for _, t in test_entries], axis=0)
    y_te = [class_to_idx[str(r["movement"]).strip()] for r, _ in test_entries]
    z_te = (x_te - mu) / sd
    preds = []
    for row in z_te:
        dists = np.sum((centroids - row[None, :]) ** 2, axis=1)
        preds.append(present_cls[int(np.argmin(dists))])
    m = _classification_metrics(y_te, preds, classes)
    return preds, {"baseline_accuracy": m["accuracy"], "baseline_macro_f1": m["macro_f1"]}


def _is_rest_label(label: str) -> bool:
    return str(label or "").strip().casefold() in ("rest", "휴식")


def _canonical_movement(label: str) -> str:
    cleaned = str(label or "").strip()
    return "Rest" if _is_rest_label(cleaned) else cleaned


def _exercise_breakdown(y_true: list[str], y_pred: list[str]) -> dict:
    ex_classes = sorted({yt for yt in y_true if not _is_rest_label(yt)})
    ex_scored = sum(1 for yt in y_true if not _is_rest_label(yt))
    rest_scored = len(y_true) - ex_scored
    if ex_scored == 0:
        return {
            "exercise_scored": 0,
            "rest_scored": rest_scored,
            "exercise_classes": [],
            "exercise_correct": 0,
            "exercise_accuracy": None,
            "exercise_macro_f1": None,
        }
    ex_correct = sum(1 for a, b in zip(y_true, y_pred) if not _is_rest_label(a) and a == b)
    f1s = []
    for c in ex_classes:
        tp = sum(1 for a, b in zip(y_true, y_pred) if a == c and b == c)
        fp = sum(1 for a, b in zip(y_true, y_pred) if a != c and b == c)
        fn = sum(1 for a, b in zip(y_true, y_pred) if a == c and b != c)
        prec = tp / (tp + fp) if (tp + fp) else 0.0
        rec = tp / (tp + fn) if (tp + fn) else 0.0
        f1s.append((2 * prec * rec / (prec + rec)) if (prec + rec) else 0.0)
    return {
        "exercise_scored": ex_scored,
        "rest_scored": rest_scored,
        "exercise_classes": ex_classes,
        "exercise_correct": ex_correct,
        "exercise_accuracy": round(ex_correct / ex_scored, 4),
        "exercise_macro_f1": round(sum(f1s) / len(f1s), 4) if f1s else None,
    }


def _fit_and_score_temporal_split(
    train_loaded: list[tuple[dict, dict]],
    test_loaded: list[tuple[dict, dict]],
    *,
    min_class_samples: int,
    epochs: int,
    batch_size: int,
    lr: float,
    device: torch.device,
    seed: int,
):
    tr_counts = Counter(str(r["movement"]).strip() for r, _ in train_loaded)
    tr_classes = sorted(m for m, c in tr_counts.items() if c >= min_class_samples)
    tr_set = set(tr_classes)
    unsupported = Counter(
        str(r["movement"]).strip() for r, _ in test_loaded
        if str(r["movement"]).strip() not in tr_set
    )
    if len(tr_classes) < 2:
        return None, dict(sorted(unsupported.items())), "학습 분할의 유효 동작이 2종 미만입니다."

    tr_eligible = [(r, t) for r, t in train_loaded if str(r["movement"]).strip() in tr_set]
    te_eligible = [(r, t) for r, t in test_loaded if str(r["movement"]).strip() in tr_set]
    if not te_eligible:
        return None, dict(sorted(unsupported.items())), "학습 분할과 평가 분할에 공통으로 등장한 동작이 없습니다."

    c2i = {c: i for i, c in enumerate(tr_classes)}
    x_tr = np.stack([t["x_pose"] for _, t in tr_eligible], axis=0)
    a_tr = np.stack([t["x_acc"] for _, t in tr_eligible], axis=0)
    h_tr = np.asarray([float(t["has_acc"]) for _, t in tr_eligible], dtype=np.float32)
    y_tr = np.asarray([c2i[str(r["movement"]).strip()] for r, _ in tr_eligible], dtype=np.int64)

    x_te = np.stack([t["x_pose"] for _, t in te_eligible], axis=0)
    a_te = np.stack([t["x_acc"] for _, t in te_eligible], axis=0)
    h_te = np.asarray([float(t["has_acc"]) for _, t in te_eligible], dtype=np.float32)
    y_te_labels = [str(r["movement"]).strip() for r, _ in te_eligible]
    y_te_days = [str(r["day"]) for r, _ in te_eligible]

    fold_model = _fit_fold(
        x_tr, a_tr, h_tr, y_tr, len(tr_classes),
        epochs=epochs, batch_size=batch_size, lr=lr, device=device, seed=seed,
    )
    pred_idx = _predict_batch(fold_model, x_te, a_te, h_te, device).argmax(axis=1)
    pred_labels = [tr_classes[int(i)] for i in pred_idx]
    base_idx, base_stats = _evaluate_metadata_baseline(tr_eligible, te_eligible, tr_classes)
    base_labels = [tr_classes[int(i)] for i in base_idx]
    tr_eligible_counts = Counter(str(r["movement"]).strip() for r, _ in tr_eligible)
    majority_cls = tr_eligible_counts.most_common(1)[0][0]
    majority_acc = round(sum(1 for lbl in y_te_labels if lbl == majority_cls) / len(y_te_labels), 4)
    return (
        {
            "classes": tr_classes,
            "y_true": y_te_labels,
            "y_days": y_te_days,
            "y_pred": pred_labels,
            "base_pred": base_labels,
            "majority_accuracy": majority_acc,
            **base_stats,
        },
        dict(sorted(unsupported.items())),
        "",
    )


def _export_and_verify_onnx(
    model: TemporalMotionNet,
    tmp_path: Path,
    sample_pose: np.ndarray,
    sample_acc: np.ndarray,
    sample_has_acc: np.ndarray,
) -> float:
    import onnxruntime as ort

    cpu_model = model.to(torch.device("cpu")).eval()
    xp = torch.from_numpy(sample_pose[:2])
    xa = torch.from_numpy(sample_acc[:2])
    xh = torch.from_numpy(sample_has_acc[:2])
    with torch.no_grad():
        ref_logits = cpu_model(xp, xa, xh).numpy()

    tmp_path.unlink(missing_ok=True)
    torch.onnx.export(
        cpu_model,
        (xp, xa, xh),
        str(tmp_path),
        opset_version=18,
        input_names=["x_pose", "x_acc", "has_acc"],
        output_names=["logits"],
        dynamic_axes={
            "x_pose": {0: "batch"},
            "x_acc": {0: "batch"},
            "has_acc": {0: "batch"},
            "logits": {0: "batch"},
        },
        dynamo=False,
    )
    sess = ort.InferenceSession(str(tmp_path), providers=["CPUExecutionProvider"])
    ort_logits = sess.run(
        None,
        {
            "x_pose": sample_pose[:2].astype(np.float32),
            "x_acc": sample_acc[:2].astype(np.float32),
            "has_acc": sample_has_acc[:2].astype(np.float32),
        },
    )[0]
    max_diff = float(np.max(np.abs(ref_logits - ort_logits)))
    if max_diff >= 1e-3:
        raise RuntimeError(f"ONNX 수치 오차 초과: max_abs_diff={max_diff:.6f}")
    return round(max_diff, 7)


def train_temporal(
    rows: list[dict],
    data_dir: Path,
    pose_by_id: dict,
    output_dir: Path,
    *,
    preview: bool = False,
    epochs: int = 50,
    batch_size: int = 32,
    lr: float = 1e-3,
    device: str = "auto",
    min_class_samples: int = 3,
    min_coverage: float = 0.2,
    seed: int = 42,
    export_onnx: bool = True,
) -> dict:
    """Evaluate strictly across days and fit the final dual-stream TCN model."""
    allowed = {"accept", "pending"} if preview else {"accept"}
    mode = "preview" if preview else "reviewed"
    candidates = [
        dict(r, movement=_canonical_movement(r.get("movement", "")))
        for r in rows
        if r.get("decision") in allowed and str(r.get("movement", "")).strip() != ""
    ]
    candidates.sort(key=lambda r: (r["day"], r["session_id"], r["id"]))

    sessions: dict[str, str] = {}
    seen_keys = set()
    loaded = []
    skipped_no_pose = 0
    for row in candidates:
        sid, day, rid = row["session_id"], row["day"], row["id"]
        if not sid or date.fromisoformat(day).isoformat() != day or sessions.setdefault(sid, day) != day:
            raise ValueError("세션별로 하나의 운동 날짜(YYYY-MM-DD)가 필요합니다.")
        if (sid, rid) in seen_keys:
            raise ValueError("한 세션에 중복된 샘플 ID가 있습니다.")
        seen_keys.add((sid, rid))
        pose_meta = pose_by_id.get(rid) or {}
        tensors = load_clip_tensors(row, data_dir, pose_meta.get("pose_file", ""), min_coverage=min_coverage)
        if tensors is None:
            skipped_no_pose += 1
            continue
        loaded.append((row, tensors))

    torch_device = resolve_device(device)
    all_days = [r["day"] for r, _ in loaded]
    unique_all_days = sorted(set(all_days))

    # Split FIRST before computing min_class_samples / class sets (prevents validation leakage).
    chrono_report: dict = {"evaluated": False}
    cross_day_report: dict = {"evaluated": False, "days": len(unique_all_days)}
    if len(unique_all_days) >= 2:
        latest_day = unique_all_days[-1]
        tr_loaded = [(r, t) for r, t in loaded if r["day"] < latest_day]
        te_loaded = [(r, t) for r, t in loaded if r["day"] == latest_day]
        res, unsupported, reason = _fit_and_score_temporal_split(
            tr_loaded, te_loaded,
            min_class_samples=min_class_samples, epochs=epochs, batch_size=batch_size,
            lr=lr, device=torch_device, seed=seed,
        )
        chrono_report = {
            "day": latest_day,
            "train_count": len(tr_loaded),
            "test_count": len(te_loaded),
            "unsupported": unsupported,
            "excluded_unsupported": unsupported,
            "evaluated": False,
        }
        if res is None:
            chrono_report["reason"] = reason
        else:
            ex_stats = _exercise_breakdown(res["y_true"], res["y_pred"])
            base_ex = _exercise_breakdown(res["y_true"], res["base_pred"])
            chrono_report.update(
                exercise_scored=ex_stats["exercise_scored"],
                rest_scored=ex_stats["rest_scored"],
            )
            if ex_stats["exercise_scored"] == 0:
                chrono_report["reason"] = "최신 날짜 평가에 포함된 운동 표본이 없습니다(휴식 구간만 공통 등장)."
            elif len(set(res["y_true"])) < 2:
                chrono_report["reason"] = "이전 날짜와 최신 날짜에 공통으로 등장한 동작이 2종 미만입니다."
            else:
                eval_classes = sorted(set(res["y_true"]) | set(res["y_pred"]))
                c2i = {c: i for i, c in enumerate(eval_classes)}
                metrics = _classification_metrics(
                    [c2i[c] for c in res["y_true"]], [c2i[c] for c in res["y_pred"]], eval_classes,
                )
                chrono_report.update(
                    evaluated=True,
                    majority_accuracy=res["majority_accuracy"],
                    baseline_accuracy=res["baseline_accuracy"],
                    baseline_macro_f1=res["baseline_macro_f1"],
                    exercise_accuracy=ex_stats["exercise_accuracy"],
                    exercise_macro_f1=ex_stats["exercise_macro_f1"],
                    baseline_exercise_macro_f1=base_ex["exercise_macro_f1"],
                    **metrics,
                )

        n_splits = min(5, len(unique_all_days))
        gkf = GroupKFold(n_splits=n_splits)
        oof_true, oof_pred, oof_base = [], [], []
        excluded_unsup: Counter[str] = Counter()
        skipped_fold_samples: Counter[str] = Counter()
        evaluated_folds = 0
        skipped_folds = 0
        per_day: dict[str, dict] = {}
        for fold_i, (ftr, fte) in enumerate(gkf.split(np.arange(len(loaded)), groups=all_days)):
            f_tr = [loaded[int(i)] for i in ftr]
            f_te = [loaded[int(i)] for i in fte]
            tr_counts_f = Counter(str(r["movement"]).strip() for r, _ in f_tr)
            tr_set_f = {m for m, c in tr_counts_f.items() if c >= min_class_samples}
            f_res, f_unsup, _ = _fit_and_score_temporal_split(
                f_tr, f_te,
                min_class_samples=min_class_samples, epochs=epochs, batch_size=batch_size,
                lr=lr, device=torch_device, seed=seed + fold_i + 1,
            )
            for r, _ in f_te:
                day_k = str(r["day"])
                entry = per_day.setdefault(
                    day_k, {"exercise_scored": 0, "rest_scored": 0, "excluded_unsupported": {}, "skipped_fold": 0},
                )
                mov_k = str(r["movement"]).strip()
                if mov_k not in tr_set_f:
                    entry["excluded_unsupported"][mov_k] = entry["excluded_unsupported"].get(mov_k, 0) + 1
                elif f_res is None:
                    entry["skipped_fold"] += 1
                    skipped_fold_samples[mov_k] += 1
            excluded_unsup.update(f_unsup)
            if f_res is None:
                skipped_folds += 1
                continue
            evaluated_folds += 1
            for day_k, mov_k in zip(f_res["y_days"], f_res["y_true"]):
                entry = per_day.setdefault(
                    day_k, {"exercise_scored": 0, "rest_scored": 0, "excluded_unsupported": {}, "skipped_fold": 0},
                )
                if _is_rest_label(mov_k):
                    entry["rest_scored"] += 1
                else:
                    entry["exercise_scored"] += 1
            oof_true.extend(f_res["y_true"])
            oof_pred.extend(f_res["y_pred"])
            oof_base.extend(f_res["base_pred"])
        per_day_sorted = {
            d: {
                "exercise_scored": v["exercise_scored"],
                "rest_scored": v["rest_scored"],
                "excluded_unsupported": dict(sorted(v["excluded_unsupported"].items())),
                "skipped_fold": v["skipped_fold"],
            }
            for d, v in sorted(per_day.items())
        }
        ex_stats = _exercise_breakdown(oof_true, oof_pred)
        base_ex = _exercise_breakdown(oof_true, oof_base)
        cross_day_report = {
            "evaluated": False,
            "days": len(unique_all_days),
            "folds": evaluated_folds,
            "planned_folds": n_splits,
            "skipped_folds": skipped_folds,
            "skipped_fold_samples": dict(sorted(skipped_fold_samples.items())),
            "exercise_scored": ex_stats["exercise_scored"],
            "rest_scored": ex_stats["rest_scored"],
            "per_day": per_day_sorted,
            "excluded_unsupported": dict(sorted(excluded_unsup.items())),
        }
        if not oof_true:
            cross_day_report["reason"] = "날짜 간 겹치는 동작이 없어 교차 날짜 평가를 수행할 수 없습니다."
        elif ex_stats["exercise_scored"] == 0:
            cross_day_report["reason"] = "교차 날짜 평가에 포함된 운동 표본이 없습니다(휴식 구간만 공통 등장)."
        elif len(set(oof_true)) < 2:
            cross_day_report["reason"] = "교차 날짜 평가에 공통으로 등장한 클래스가 2종 미만입니다."
        else:
            cv_classes = sorted(set(oof_true) | set(oof_pred) | set(oof_base))
            c2i = {c: i for i, c in enumerate(cv_classes)}
            base_m = _classification_metrics(
                [c2i[c] for c in oof_true], [c2i[c] for c in oof_base], cv_classes,
            )
            cross_day_report.update(
                evaluated=True,
                baseline_accuracy=base_m["accuracy"],
                baseline_macro_f1=base_m["macro_f1"],
                exercise_accuracy=ex_stats["exercise_accuracy"],
                exercise_macro_f1=ex_stats["exercise_macro_f1"],
                baseline_exercise_macro_f1=base_ex["exercise_macro_f1"],
                **_classification_metrics(
                    [c2i[c] for c in oof_true], [c2i[c] for c in oof_pred], cv_classes,
                ),
            )
    else:
        latest_day = unique_all_days[0] if unique_all_days else ""
        chrono_report = {"day": latest_day, "evaluated": False, "reason": "최신일 평가를 위해 서로 다른 운동일이 2일 이상 필요합니다."}
        cross_day_report["reason"] = "교차 날짜 평가를 위해 서로 다른 운동일이 2일 이상 필요합니다."

    # Apply global min_class_samples ONLY for final full-dataset model.
    raw_counts = Counter(str(r["movement"]).strip() for r, _ in loaded)
    rare_classes = {k: v for k, v in sorted(raw_counts.items()) if v < min_class_samples}
    eligible = [(r, t) for r, t in loaded if raw_counts[str(r["movement"]).strip()] >= min_class_samples]
    classes = sorted({str(r["movement"]).strip() for r, _ in eligible})

    summary = {
        "path": None,
        "selected": len(eligible),
        "skipped_no_pose": skipped_no_pose,
        "skipped_rare_classes": rare_classes,
        "classes": classes,
        "evaluation": {},
    }
    if len(classes) < 2:
        print(f"시계열 학습 보류 · 유효 동작 2종 미만 (포즈 미준비 {skipped_no_pose}개, 소수 제외 {rare_classes})")
        return summary

    class_to_idx = {c: i for i, c in enumerate(classes)}
    x_pose = np.stack([t["x_pose"] for _, t in eligible], axis=0)
    x_acc = np.stack([t["x_acc"] for _, t in eligible], axis=0)
    has_acc = np.asarray([float(t["has_acc"]) for _, t in eligible], dtype=np.float32)
    y = np.asarray([class_to_idx[str(r["movement"]).strip()] for r, _ in eligible], dtype=np.int64)

    print(
        f"{'예비' if preview else '검수'} 시계열 학습 · 샘플 {len(eligible)}개 · 동작 {len(classes)}종"
        f" · 센서 {int(has_acc.sum())}/{len(eligible)} · device={torch_device}",
        flush=True,
    )

    evaluation = {
        "latest_day_holdout": chrono_report,
        "cross_day_group_kfold": cross_day_report,
        "skipped_no_pose": skipped_no_pose,
        "skipped_rare_classes": rare_classes,
    }
    if chrono_report["evaluated"]:
        ex_f1 = chrono_report.get("exercise_macro_f1")
        ex_str = f", 운동 macro-F1 {ex_f1:.3f}" if (chrono_report.get("rest_scored", 0) > 0 and ex_f1 is not None) else ""
        print(
            f"최신일({latest_day}) 평가: {chrono_report['correct']}/{chrono_report['scored']}"
            f" (acc {chrono_report['accuracy']:.1%}, macro-F1 {chrono_report['macro_f1']:.3f}{ex_str},"
            f" 다수 기준 {chrono_report['majority_accuracy']:.1%}, 메타 기준 {chrono_report['baseline_accuracy']:.1%})"
        )
    else:
        print(f"최신일({latest_day}) 평가 보류 · {chrono_report['reason']}")
    if cross_day_report["evaluated"]:
        ex_f1 = cross_day_report.get("exercise_macro_f1")
        ex_str = f", 운동 macro-F1 {ex_f1:.3f}" if (cross_day_report.get("rest_scored", 0) > 0 and ex_f1 is not None) else ""
        fold_txt = (
            f"{cross_day_report['folds']}/{cross_day_report['planned_folds']}폴드"
            if cross_day_report.get("skipped_folds", 0) > 0
            else f"{cross_day_report['folds']}폴드"
        )
        print(
            f"교차 날짜({fold_txt}) 평가: {cross_day_report['correct']}/{cross_day_report['scored']}"
            f" (acc {cross_day_report['accuracy']:.1%}, macro-F1 {cross_day_report['macro_f1']:.3f}{ex_str},"
            f" 메타 기준 {cross_day_report['baseline_accuracy']:.1%})"
        )
    elif cross_day_report.get("reason"):
        print(f"교차 날짜 평가 보류 · {cross_day_report['reason']}")

    # Final model trained on all eligible samples.
    final_model = _fit_fold(
        x_pose, x_acc, has_acc, y, len(classes),
        epochs=epochs, batch_size=batch_size, lr=lr, device=torch_device, seed=seed,
    )

    folder = Path(output_dir)
    folder.mkdir(parents=True, exist_ok=True, mode=0o700)
    pt_path = folder / f"temporal_{mode}.pt"
    onnx_path = folder / f"temporal_{mode}.onnx"
    meta_path = folder / f"temporal_{mode}.json"

    by_session: dict[str, set[str]] = {}
    by_session_pairs: dict[str, list[tuple[str, str]]] = {}
    all_pairs: list[tuple[str, str]] = []
    for r, _ in eligible:
        sid, rid, mov = r["session_id"], r["id"], str(r["movement"]).strip()
        by_session.setdefault(sid, set()).add(rid)
        by_session_pairs.setdefault(sid, []).append((rid, mov))
        all_pairs.append((rid, mov))
    trained_sample_ids = sorted({r["id"] for r, _ in eligible})
    overall_fp = _label_fingerprint(all_pairs, feature_version=PREPROCESS_VERSION)
    trained_sessions = {
        sid: {
            "day": sessions[sid],
            "count": len(sids),
            "sample_ids": sorted(sids),
            "label_fingerprint": _label_fingerprint(by_session_pairs[sid], feature_version=PREPROCESS_VERSION),
        }
        for sid, sids in sorted(by_session.items())
    }
    class_counts = {c: int(np.sum(y == i)) for i, c in enumerate(classes)}

    config = {
        "preprocess_version": PREPROCESS_VERSION,
        "seq_len": SEQ_LEN,
        "pose_channels": POSE_CHANNELS,
        "acc_channels": ACC_CHANNELS,
        "core_context_margin": CORE_CONTEXT_MARGIN,
        "epochs": epochs,
        "batch_size": batch_size,
        "lr": lr,
        "min_class_samples": min_class_samples,
        "min_coverage": min_coverage,
        "cls_loss": "sample_weighted_smoothed_ce",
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
                tmp_onnx = folder / f".temporal_{mode}.tmp.onnx"
                onnx_max_diff = _export_and_verify_onnx(final_model, tmp_onnx, x_pose, x_acc, has_acc)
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
            print(f"ONNX 내보내기 & 검증 완료 · {onnx_path} (max_diff={onnx_max_diff})")
        else:
            onnx_path.unlink(missing_ok=True)

        artifact = {
            "version": 1,
            "feature_version": PREPROCESS_VERSION,
            "label_fingerprint": overall_fp,
            "mode": mode,
            "algorithm": "dual_tcn_v1",
            "classes": classes,
            "class_counts": class_counts,
            "eval_holdout_day": latest_day,
            "trained_sample_ids": trained_sample_ids,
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
    print(f"시계열 모델 저장 완료 · {meta_path}")
    return summary


def _resolve_onnx_path(folder: Path, mode: str, meta: dict) -> Path | None:
    artifacts = meta.get("artifacts") if isinstance(meta.get("artifacts"), dict) else None
    if artifacts is not None and "onnx" in artifacts:
        name = str(artifacts.get("onnx") or "").strip()
        if not name:
            return None
        cand = folder / name
        return cand if cand.is_file() else None
    cand = folder / f"temporal_{mode}.onnx"
    return cand if cand.is_file() else None


def _file_sig(path: Path | None) -> list:
    if path is None or not path.is_file():
        return [False, 0, 0]
    st = path.stat()
    return [True, st.st_mtime_ns, st.st_size]


def is_compatible_model(meta: dict) -> bool:
    """Return True when a saved temporal model matches the current feature schema."""
    if not isinstance(meta, dict):
        return False
    cfg = meta.get("config") if isinstance(meta.get("config"), dict) else {}
    return (
        meta.get("feature_version") == PREPROCESS_VERSION
        and cfg.get("preprocess_version") == PREPROCESS_VERSION
        and cfg.get("pose_channels") == POSE_CHANNELS
        and cfg.get("acc_channels") == ACC_CHANNELS
    )


def select_prediction_model(model_dir: Path) -> tuple[str, dict] | None:
    """Pick the best available temporal model for Active Learning hints."""
    folder = Path(model_dir)
    candidates: dict[str, dict] = {}
    for mode in ("reviewed", "preview"):
        meta = _read_json(folder / f"temporal_{mode}.json")
        if not is_compatible_model(meta):
            continue
        classes = meta.get("classes") or ()
        if len(classes) < 2:
            continue
        if _preferred_artifact(folder, mode, meta) is not None:
            candidates[mode] = meta
    if not candidates:
        return None
    if len(candidates) == 1:
        mode = next(iter(candidates))
        return mode, candidates[mode]
    if len(candidates["preview"].get("classes") or ()) > len(candidates["reviewed"].get("classes") or ()):
        return "preview", candidates["preview"]
    return "reviewed", candidates["reviewed"]


def _preferred_artifact(model_dir: Path, mode: str, meta: dict) -> tuple[str, Path] | None:
    folder = Path(model_dir)
    onnx_path = _resolve_onnx_path(folder, mode, meta)
    if onnx_path is not None:
        return "onnx", onnx_path
    artifacts = meta.get("artifacts") if isinstance(meta.get("artifacts"), dict) else {}
    pt_name = str(artifacts.get("pt") or f"temporal_{mode}.pt").strip()
    if pt_name:
        pt_path = folder / pt_name
        if pt_path.is_file():
            return "torch", pt_path
    return None


def prediction_fingerprint(
    mode: str,
    meta: dict,
    model_dir: Path,
    rows: list[dict],
    pose_by_id: dict,
    data_dir: Path | None = None,
) -> str:
    """Compute a deterministic cache key sensitive to artifact, config, and input file changes."""
    art = _preferred_artifact(model_dir, mode, meta)
    art_sig = None
    if art is not None:
        _, art_path = art
        st = art_path.stat()
        art_sig = [art_path.name, st.st_mtime_ns, st.st_size]
    root = Path(data_dir) if data_dir is not None else Path(model_dir).parent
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
            *_file_sig(root / pose_file),
            acc_file,
            *_file_sig(root / acc_file if acc_file else None),
        ])
    row_sigs.sort()
    payload = {
        "version": PRED_CACHE_VERSION,
        "preprocess_version": cfg.get("preprocess_version", PREPROCESS_VERSION),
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


def predict_dataset(
    rows: list[dict],
    data_dir: Path,
    pose_by_id: dict,
    model_dir: Path,
    *,
    batch_size: int = 128,
) -> dict | None:
    """Run cached batched inference over all pose-extracted clips."""
    selected = select_prediction_model(model_dir)
    if selected is None:
        return None
    mode, meta = selected
    folder = Path(model_dir)
    art = _preferred_artifact(folder, mode, meta)
    if art is None:
        return None
    backend, art_path = art

    fp = prediction_fingerprint(mode, meta, folder, rows, pose_by_id, data_dir=data_dir)
    cache_path = folder / "temporal_predictions.json"
    cached = _read_json(cache_path)
    if isinstance(cached, dict) and cached.get("version") == PRED_CACHE_VERSION and cached.get("fingerprint") == fp:
        return cached

    classes = list(meta["classes"])
    min_cov = float((meta.get("config") or {}).get("min_coverage", 0.2))
    trained_ids = set(meta.get("trained_sample_ids") or ())

    items = []
    for row in rows:
        rid = row.get("id")
        pose_file = (pose_by_id.get(rid) or {}).get("pose_file", "")
        if not rid or not pose_file:
            continue
        tensors = load_clip_tensors(row, data_dir, pose_file, min_coverage=min_cov)
        if tensors is not None:
            items.append((rid, tensors))

    predictions: dict[str, dict] = {}
    if items:
        ort_sess = None
        torch_model = None
        if backend == "onnx":
            import onnxruntime as ort

            ort_sess = ort.InferenceSession(str(art_path), providers=["CPUExecutionProvider"])
        else:
            ckpt = torch.load(art_path, map_location="cpu", weights_only=True)
            torch_model = TemporalMotionNet(len(classes))
            torch_model.load_state_dict(ckpt["state_dict"])
            torch_model.eval()

        step = max(1, int(batch_size))
        for start in range(0, len(items), step):
            chunk = items[start:start + step]
            xp = np.stack([t["x_pose"] for _, t in chunk], axis=0).astype(np.float32)
            xa = np.stack([t["x_acc"] for _, t in chunk], axis=0).astype(np.float32)
            xh = np.asarray([float(t["has_acc"]) for _, t in chunk], dtype=np.float32)
            if ort_sess is not None:
                logits_batch = ort_sess.run(None, {"x_pose": xp, "x_acc": xa, "has_acc": xh})[0]
            else:
                with torch.no_grad():
                    logits_batch = torch_model(
                        torch.from_numpy(xp), torch.from_numpy(xa), torch.from_numpy(xh)
                    ).numpy()
            for (rid, _), logits in zip(chunk, logits_batch):
                shifted = logits - logits.max()
                probs = np.exp(shifted)
                probs /= probs.sum()
                order = np.argsort(probs)[::-1]
                i1 = int(order[0])
                i2 = int(order[1]) if len(order) > 1 else i1
                predictions[rid] = {
                    "pred": classes[i1],
                    "conf": round(float(probs[i1]), 4),
                    "top2": classes[i2] if len(order) > 1 else "",
                    "top2_conf": round(float(probs[i2]), 4) if len(order) > 1 else 0.0,
                    "trained": rid in trained_ids,
                }

    doc = {
        "version": PRED_CACHE_VERSION,
        "model_mode": mode,
        "backend": backend,
        "model_classes": classes,
        "fingerprint": fp,
        "predictions": predictions,
    }
    _write_json(cache_path, doc)
    return doc


def predict_sample(
    row: dict,
    data_dir: Path,
    pose_file: str,
    model_dir: Path,
    *,
    preview: bool = False,
    use_onnx: bool = False,
    top_k: int = 3,
) -> dict:
    """Run inference on one clip using either PyTorch (.pt) or ONNX Runtime (.onnx)."""
    mode = "preview" if preview else "reviewed"
    folder = Path(model_dir)
    meta = _read_json(folder / f"temporal_{mode}.json")
    if not meta or not meta.get("classes"):
        raise ValueError(f"먼저 시계열 모델을 학습하세요: temporal_{mode}.json 없음")
    if not is_compatible_model(meta):
        raise ValueError(
            f"구버전 시계열 모델입니다 (현재 v{PREPROCESS_VERSION}/{POSE_CHANNELS}ch). "
            f"train-temporal{' --preview' if preview else ''}로 재학습하세요."
        )
    classes = list(meta["classes"])
    min_cov = float((meta.get("config") or {}).get("min_coverage", 0.2))
    tensors = load_clip_tensors(row, data_dir, pose_file, min_coverage=min_cov)
    if tensors is None:
        raise ValueError("포즈 파일이 없거나 타겟 커버리지가 부족합니다.")

    xp = tensors["x_pose"][None, ...]
    xa = tensors["x_acc"][None, ...]
    xh = np.asarray([float(tensors["has_acc"])], dtype=np.float32)

    if use_onnx:
        import onnxruntime as ort

        onnx_path = _resolve_onnx_path(folder, mode, meta)
        if onnx_path is None:
            raise ValueError("현재 모델 버전에 ONNX 파일이 없습니다. --no-onnx 없이 재학습하세요.")
        sess = ort.InferenceSession(str(onnx_path), providers=["CPUExecutionProvider"])
        logits = sess.run(None, {"x_pose": xp, "x_acc": xa, "has_acc": xh})[0][0]
        backend = "onnx"
    else:
        pt_name = (meta.get("artifacts") or {}).get("pt") or f"temporal_{mode}.pt"
        ckpt = torch.load(folder / pt_name, map_location="cpu", weights_only=True)
        model = TemporalMotionNet(len(classes))
        model.load_state_dict(ckpt["state_dict"])
        model.eval()
        with torch.no_grad():
            logits = model(torch.from_numpy(xp), torch.from_numpy(xa), torch.from_numpy(xh)).numpy()[0]
        backend = "torch"

    shifted = logits - logits.max()
    probs = np.exp(shifted)
    probs /= probs.sum()
    order = np.argsort(probs)[::-1][: max(1, min(top_k, len(classes)))]
    top = [(classes[int(i)], round(float(probs[int(i)]), 4)) for i in order]
    trained_ids = set(meta.get("trained_sample_ids") or ())
    return {
        "predicted": top[0][0],
        "confidence": top[0][1],
        "top_k": top,
        "has_acc": bool(xh[0] > 0.5),
        "backend": backend,
        "trained_state": "trained" if row.get("id") in trained_ids else "untrained",
    }
