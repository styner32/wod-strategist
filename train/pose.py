"""Target-only pose extraction using Apache 2.0 YOLOX + RTMPose + ByteTrack.

This module is lazily imported by ``train/run.py pose`` so Step 1 commands stay
pure Python standard library. No AGPL / ultralytics packages are used.
"""

from __future__ import annotations

import json
import math
import os
import subprocess
from pathlib import Path
from tempfile import NamedTemporaryFile

import cv2
import numpy as np
import supervision as sv
import trackers

COCO_KEYPOINTS = (
    "nose",
    "left_eye",
    "right_eye",
    "left_ear",
    "right_ear",
    "left_shoulder",
    "right_shoulder",
    "left_elbow",
    "right_elbow",
    "left_wrist",
    "right_wrist",
    "left_hip",
    "right_hip",
    "left_knee",
    "right_knee",
    "left_ankle",
    "right_ankle",
)

POSE_SCHEMA_VERSION = 2

COCO_SKELETON = (
    (0, 1), (0, 2), (1, 3), (2, 4),
    (5, 6), (5, 7), (7, 9), (6, 8), (8, 10),
    (5, 11), (6, 12), (11, 12),
    (11, 13), (13, 15), (12, 14), (14, 16),
)

DEFAULT_MODELS = {
    "lightweight": {
        "det": "https://github.com/Megvii-BaseDetection/YOLOX/releases/download/0.1.1rc0/yolox_tiny.onnx",
        "det_input_size": (416, 416),
        "pose": "https://download.openmmlab.com/mmpose/v1/projects/rtmposev1/onnx_sdk/rtmpose-s_simcc-body7_pt-body7_420e-256x192-acd4a1ef_20230504.zip",
        "pose_input_size": (192, 256),
    },
    "balanced": {
        "det": "https://github.com/Megvii-BaseDetection/YOLOX/releases/download/0.1.1rc0/yolox_m.onnx",
        "det_input_size": (640, 640),
        "pose": "https://download.openmmlab.com/mmpose/v1/projects/rtmposev1/onnx_sdk/rtmpose-m_simcc-body7_pt-body7_420e-256x192-e48f03d0_20230504.zip",
        "pose_input_size": (192, 256),
    },
    "performance": {
        "det": "https://github.com/Megvii-BaseDetection/YOLOX/releases/download/0.1.1rc0/yolox_x.onnx",
        "det_input_size": (640, 640),
        "pose": "https://download.openmmlab.com/mmpose/v1/projects/rtmposev1/onnx_sdk/rtmpose-x_simcc-body7_pt-body7_700e-384x288-71d7b7e9_20230629.zip",
        "pose_input_size": (288, 384),
    },
}


def _read_json(path: Path):
    return json.loads(path.read_text(encoding="utf-8")) if path.is_file() else {}


def _write_json(path: Path, payload) -> None:
    path.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
    with NamedTemporaryFile("w", encoding="utf-8", dir=path.parent, delete=False) as f:
        json.dump(payload, f, ensure_ascii=False, allow_nan=False, indent=2)
        tmp = Path(f.name)
    tmp.replace(path)


def anchor_to_xyxy(box_2d, width: int, height: int) -> np.ndarray:
    """Convert normalized [ymin, xmin, ymax, xmax] (0..1000) to pixel [x1, y1, x2, y2]."""
    ymin, xmin, ymax, xmax = (float(v) for v in box_2d)
    x1 = max(0.0, min(float(width), xmin * width / 1000.0))
    y1 = max(0.0, min(float(height), ymin * height / 1000.0))
    x2 = max(x1, min(float(width), xmax * width / 1000.0))
    y2 = max(y1, min(float(height), ymax * height / 1000.0))
    return np.array([x1, y1, x2, y2], dtype=np.float32)


def xyxy_to_norm_yxyx(xyxy, width: int, height: int) -> list[float]:
    """Convert pixel [x1, y1, x2, y2] to normalized [ymin, xmin, ymax, xmax] (0..1000)."""
    x1, y1, x2, y2 = (float(v) for v in xyxy)
    w = max(float(width), 1.0)
    h = max(float(height), 1.0)
    return [
        round(max(0.0, min(1000.0, y1 * 1000.0 / h)), 2),
        round(max(0.0, min(1000.0, x1 * 1000.0 / w)), 2),
        round(max(0.0, min(1000.0, y2 * 1000.0 / h)), 2),
        round(max(0.0, min(1000.0, x2 * 1000.0 / w)), 2),
    ]


def bbox_iou(a, b) -> float:
    ax1, ay1, ax2, ay2 = (float(v) for v in a)
    bx1, by1, bx2, by2 = (float(v) for v in b)
    ix1, iy1 = max(ax1, bx1), max(ay1, by1)
    ix2, iy2 = min(ax2, bx2), min(ay2, by2)
    inter = max(0.0, ix2 - ix1) * max(0.0, iy2 - iy1)
    if inter <= 0.0:
        return 0.0
    area_a = max(0.0, ax2 - ax1) * max(0.0, ay2 - ay1)
    area_b = max(0.0, bx2 - bx1) * max(0.0, by2 - by1)
    union = area_a + area_b - inter
    return float(inter / union) if union > 0.0 else 0.0


def _center_and_diag(box) -> tuple[float, float, float]:
    x1, y1, x2, y2 = (float(v) for v in box)
    return (x1 + x2) * 0.5, (y1 + y2) * 0.5, math.hypot(max(0.0, x2 - x1), max(0.0, y2 - y1))


def core_frame_mask(frame_times: np.ndarray, core_start: float, core_end: float) -> np.ndarray:
    """Select original frames in half-open [core_start, core_end) with safe fallbacks."""
    if len(frame_times) == 0:
        return np.zeros((0,), dtype=bool)
    if core_end > core_start:
        mask = (frame_times >= core_start - 1e-6) & (frame_times < core_end - 1e-6)
        if np.any(mask):
            return mask
        inc = (frame_times >= core_start - 1e-6) & (frame_times <= core_end + 1e-6)
        if np.any(inc):
            return inc
    return np.ones((len(frame_times),), dtype=bool)


def normalize_pose_sequence(
    keypoints_xy: np.ndarray,
    scores: np.ndarray,
    target_present: np.ndarray,
    width: int,
    height: int,
    min_score: float = 0.2,
) -> tuple[np.ndarray, np.ndarray]:
    """Return image-normalized and pelvis-centered torso-scaled (T, 17, 3) float32 arrays."""
    T = int(len(target_present))
    kp_img = np.zeros((T, 17, 3), dtype=np.float32)
    kp_rel = np.zeros((T, 17, 3), dtype=np.float32)
    if T == 0:
        return kp_img, kp_rel

    w = max(float(width), 1.0)
    h = max(float(height), 1.0)

    # First pass: collect reliable torso lengths for clip-level fallback scale.
    torso_scales = []
    for t in range(T):
        if not bool(target_present[t]):
            continue
        sc = scores[t]
        xy = keypoints_xy[t]
        if all(sc[idx] >= min_score for idx in (5, 6, 11, 12)):
            sh_mid = 0.5 * (xy[5] + xy[6])
            hp_mid = 0.5 * (xy[11] + xy[12])
            dist = float(np.linalg.norm(sh_mid - hp_mid))
            if dist >= 10.0:
                torso_scales.append(dist)
    median_torso = float(np.median(torso_scales)) if torso_scales else 0.0

    for t in range(T):
        if not bool(target_present[t]):
            continue
        xy = np.asarray(keypoints_xy[t], dtype=np.float32)
        sc = np.asarray(scores[t], dtype=np.float32)
        kp_img[t, :, 0] = xy[:, 0] / w
        kp_img[t, :, 1] = xy[:, 1] / h
        kp_img[t, :, 2] = sc

        if sc[11] >= min_score and sc[12] >= min_score:
            center = 0.5 * (xy[11] + xy[12])
        elif sc[5] >= min_score and sc[6] >= min_score:
            center = 0.5 * (xy[5] + xy[6])
        else:
            vis = sc >= min_score
            center = xy[vis].mean(axis=0) if np.any(vis) else xy.mean(axis=0)

        scale = 0.0
        if all(sc[idx] >= min_score for idx in (5, 6, 11, 12)):
            dist = float(np.linalg.norm(0.5 * (xy[5] + xy[6]) - 0.5 * (xy[11] + xy[12])))
            if dist >= 10.0:
                scale = dist
        if scale <= 0.0 and median_torso >= 10.0:
            scale = median_torso
        if scale <= 0.0:
            vis = sc >= min_score
            pts = xy[vis] if np.any(vis) else xy
            span = float(max(pts[:, 0].max() - pts[:, 0].min(), pts[:, 1].max() - pts[:, 1].min()))
            scale = span
        scale = max(scale, 1e-3)

        kp_rel[t, :, :2] = (xy - center) / scale
        kp_rel[t, :, 2] = sc

    return kp_img, kp_rel


class TargetTrackSelector:
    """Lock onto the target athlete track using sparse media-clock tracking anchors."""

    def __init__(self, anchors: list[dict], width: int, height: int):
        self.anchors = sorted(anchors or (), key=lambda a: float(a["t"]))
        self.width = width
        self.height = height
        self.locked_id: int | None = None
        self.last_box: np.ndarray | None = None
        self.last_seen_t: float | None = None
        self.ever_acquired = False
        self.id_switches = 0

    def _nearest_anchor(self, t_local: float) -> tuple[float | None, np.ndarray | None]:
        best_dt = None
        best_anchor = None
        for a in self.anchors:
            dt = abs(float(a["t"]) - t_local)
            if dt > 6.0:
                continue
            if best_dt is None or dt < best_dt:
                best_dt = dt
                best_anchor = a
        if best_anchor is None:
            return None, None
        return best_dt, anchor_to_xyxy(best_anchor["box_2d"], self.width, self.height)

    def _record_match(self, tid: int, box: np.ndarray, t_local: float) -> None:
        if tid >= 0:
            if self.locked_id is not None and tid != self.locked_id:
                self.id_switches += 1
            self.locked_id = tid
        self.last_box = np.asarray(box, dtype=np.float32).copy()
        self.last_seen_t = float(t_local)
        self.ever_acquired = True

    def select(
        self,
        t_local: float,
        track_ids,
        boxes_xyxy,
    ) -> tuple[int | None, np.ndarray | None]:
        dt, anchor_xyxy = self._nearest_anchor(t_local)
        n = len(boxes_xyxy)
        if n == 0:
            return None, anchor_xyxy

        ids = [int(tid) for tid in track_ids]
        boxes = [np.asarray(b, dtype=np.float32) for b in boxes_xyxy]

        # 1. Continuity check on currently locked confirmed track ID.
        if self.locked_id is not None and self.locked_id in ids:
            idx = ids.index(self.locked_id)
            cand_box = boxes[idx]
            keep = True
            if self.last_box is not None:
                px, py, pdiag = _center_and_diag(self.last_box)
                cx, cy, _ = _center_and_diag(cand_box)
                if math.hypot(cx - px, cy - py) > 0.75 * max(pdiag, 40.0):
                    keep = False
            if keep and anchor_xyxy is not None and dt is not None and dt <= 1.0:
                locked_iou = bbox_iou(cand_box, anchor_xyxy)
                best_other_iou = max(
                    (bbox_iou(b, anchor_xyxy) for i, b in enumerate(boxes) if i != idx),
                    default=0.0,
                )
                if locked_iou < 0.15 and best_other_iou >= 0.45:
                    keep = False
            if keep:
                self._record_match(self.locked_id, cand_box, t_local)
                return idx, anchor_xyxy

        # 2. Re-acquire via nearby tracking anchor (confirmed tracks preferred).
        if anchor_xyxy is not None and dt is not None:
            thr = 0.20 if dt <= 1.5 else 0.12
            confirmed_best = max(
                ((bbox_iou(b, anchor_xyxy), i) for i, b in enumerate(boxes) if ids[i] >= 0),
                default=(0.0, -1),
            )
            if confirmed_best[1] >= 0 and confirmed_best[0] >= thr:
                idx = confirmed_best[1]
                self._record_match(ids[idx], boxes[idx], t_local)
                return idx, anchor_xyxy
            any_best = max(
                ((bbox_iou(b, anchor_xyxy), i) for i, b in enumerate(boxes)),
                default=(0.0, -1),
            )
            if any_best[1] >= 0 and any_best[0] >= thr:
                idx = any_best[1]
                self._record_match(ids[idx], boxes[idx], t_local)
                return idx, anchor_xyxy
            return None, anchor_xyxy

        # 3. Short-gap re-link against last locked box to avoid tracker ID flicker.
        if self.last_box is not None and self.last_seen_t is not None and (t_local - self.last_seen_t) <= 1.0:
            relink = max(
                ((bbox_iou(b, self.last_box), i) for i, b in enumerate(boxes) if ids[i] >= 0),
                default=(0.0, -1),
            )
            if relink[1] >= 0 and relink[0] >= 0.30:
                idx = relink[1]
                self._record_match(ids[idx], boxes[idx], t_local)
                return idx, anchor_xyxy

        # 4. Initial single-person fallback only when the entire clip has zero anchors.
        if not self.anchors and n == 1 and not self.ever_acquired:
            self._record_match(ids[0], boxes[0], t_local)
            return 0, None

        return None, anchor_xyxy


def select_qa_clips(pose_rows: list[dict], max_qa: int = 5) -> list[dict]:
    """Select lowest-quality clips plus representative movement/rest spread for quick QA."""
    if not pose_rows or max_qa <= 0:
        return []
    target_n = min(max_qa, len(pose_rows), max(2, round(len(pose_rows) * 0.05)))
    if len(pose_rows) <= target_n:
        return list(pose_rows)

    worst_limit = min(3, target_n)
    ordered_worst = sorted(
        pose_rows,
        key=lambda r: (float(r.get("target_coverage", 0.0)), float(r.get("mean_kpt_score", 0.0)), str(r["id"])),
    )
    selected = []
    seen = set()
    for row in ordered_worst[:worst_limit]:
        selected.append(row)
        seen.add(row["id"])

    if len(selected) < target_n:
        by_movement: dict[str, list[dict]] = {}
        for row in pose_rows:
            if row["id"] in seen:
                continue
            by_movement.setdefault(str(row.get("movement", "")), []).append(row)
        for mov in sorted(by_movement):
            if len(selected) >= target_n:
                break
            group = sorted(by_movement[mov], key=lambda r: str(r["id"]))
            pick = group[len(group) // 2]
            selected.append(pick)
            seen.add(pick["id"])

    if len(selected) < target_n:
        remaining = [r for r in sorted(pose_rows, key=lambda r: str(r["id"])) if r["id"] not in seen]
        need = target_n - len(selected)
        if need == 1 and remaining:
            selected.append(remaining[len(remaining) // 2])
        elif remaining:
            for i in range(need):
                idx = round(i * (len(remaining) - 1) / max(1, need - 1))
                cand = remaining[idx]
                if cand["id"] not in seen:
                    selected.append(cand)
                    seen.add(cand["id"])
    return selected[:target_n]


def build_models(
    mode: str = "balanced",
    device: str = "auto",
    det_model: str | None = None,
    pose_model: str | None = None,
):
    """Load Apache 2.0 YOLOX COCO person detector + RTMPose 17-keypoint estimator."""
    import onnxruntime as ort
    from rtmlib import RTMPose, YOLOX

    if mode not in DEFAULT_MODELS:
        raise ValueError(f"지원하지 않는 모드입니다: {mode}")
    spec = DEFAULT_MODELS[mode]
    det_src = det_model or spec["det"]
    pose_src = pose_model or spec["pose"]
    det_size = spec["det_input_size"]
    pose_size = spec["pose_input_size"]

    if device == "auto":
        candidates = ["mps", "cpu"] if "CoreMLExecutionProvider" in ort.get_available_providers() else ["cpu"]
    else:
        candidates = [device]

    last_err = None
    det = pose = None
    chosen = None
    for dev in candidates:
        try:
            det = YOLOX(det_src, model_input_size=det_size, det_mode="multiclass", score_thr=0.35,
                        backend="onnxruntime", device=dev)
            pose = RTMPose(pose_src, model_input_size=pose_size, backend="onnxruntime", device=dev)
            chosen = dev
            break
        except Exception as exc:  # pragma: no cover - runtime provider fallback
            last_err = exc
    if det is None or pose is None:
        raise RuntimeError(f"ONNX 모델 초기화 실패: {last_err}") from last_err

    def detect_persons(frame: np.ndarray) -> tuple[np.ndarray, np.ndarray]:
        result = det(frame)
        if isinstance(result, tuple) and len(result) == 2:
            boxes, cls_inds = result
            boxes = np.asarray(boxes, dtype=np.float32)
            cls_inds = np.asarray(cls_inds, dtype=int)
            if boxes.size == 0:
                return np.empty((0, 4), dtype=np.float32), np.empty((0,), dtype=np.float32)
            boxes = boxes[cls_inds == 0]
        else:
            boxes = np.asarray(result, dtype=np.float32)
        if boxes.size == 0:
            return np.empty((0, 4), dtype=np.float32), np.empty((0,), dtype=np.float32)
        boxes = boxes.reshape(-1, 4)
        scores = np.full((len(boxes),), 0.9, dtype=np.float32)
        return boxes, scores

    def estimate_pose(frame: np.ndarray, bbox_xyxy: np.ndarray) -> tuple[np.ndarray, np.ndarray]:
        kpts, scs = pose(frame, bboxes=[list(float(v) for v in bbox_xyxy)])
        return np.asarray(kpts[0], dtype=np.float32), np.asarray(scs[0], dtype=np.float32)

    return detect_persons, estimate_pose, chosen


def _annotate_frame(
    frame: np.ndarray,
    det_boxes: np.ndarray,
    target_box: np.ndarray | None,
    target_id: int | None,
    anchor_box: np.ndarray | None,
    kpts_xy: np.ndarray | None,
    kpts_score: np.ndarray | None,
    label: str,
    t_local: float,
    mask_bystanders: bool,
) -> np.ndarray:
    canvas = frame.copy()
    h, w = canvas.shape[:2]

    if mask_bystanders and len(det_boxes) > 0:
        orig_target = None
        tx1 = ty1 = tx2 = ty2 = 0
        if target_box is not None:
            tx1 = max(0, int(math.floor(target_box[0])))
            ty1 = max(0, int(math.floor(target_box[1])))
            tx2 = min(w, int(math.ceil(target_box[2])))
            ty2 = min(h, int(math.ceil(target_box[3])))
            if tx2 > tx1 and ty2 > ty1:
                orig_target = frame[ty1:ty2, tx1:tx2].copy()
        for box in det_boxes:
            if target_box is not None and bbox_iou(box, target_box) > 0.5:
                continue
            x1 = max(0, int(math.floor(box[0])))
            y1 = max(0, int(math.floor(box[1])))
            x2 = min(w, int(math.ceil(box[2])))
            y2 = min(h, int(math.ceil(box[3])))
            if x2 > x1 and y2 > y1:
                canvas[y1:y2, x1:x2] = cv2.GaussianBlur(canvas[y1:y2, x1:x2], (51, 51), 0)
        if orig_target is not None:
            canvas[ty1:ty2, tx1:tx2] = orig_target

    for box in det_boxes:
        if target_box is not None and bbox_iou(box, target_box) > 0.5:
            continue
        cv2.rectangle(canvas, (int(box[0]), int(box[1])), (int(box[2]), int(box[3])), (150, 150, 150), 1)

    if anchor_box is not None:
        cv2.rectangle(
            canvas,
            (int(anchor_box[0]), int(anchor_box[1])),
            (int(anchor_box[2]), int(anchor_box[3])),
            (0, 190, 255),
            2,
        )

    conf_str = "-"
    if target_box is not None:
        cv2.rectangle(
            canvas,
            (int(target_box[0]), int(target_box[1])),
            (int(target_box[2]), int(target_box[3])),
            (40, 220, 80),
            2,
        )
        tag = f"TARGET #{target_id}" if target_id is not None and target_id >= 0 else "TARGET"
        cv2.putText(canvas, tag, (int(target_box[0]), max(18, int(target_box[1]) - 6)),
                    cv2.FONT_HERSHEY_SIMPLEX, 0.55, (40, 220, 80), 2, cv2.LINE_AA)
        if kpts_xy is not None and kpts_score is not None:
            vis = kpts_score >= 0.3
            if np.any(vis):
                conf_str = f"{float(kpts_score[vis].mean()):.2f}"
            for i, j in COCO_SKELETON:
                if kpts_score[i] >= 0.3 and kpts_score[j] >= 0.3:
                    p1 = (int(round(kpts_xy[i, 0])), int(round(kpts_xy[i, 1])))
                    p2 = (int(round(kpts_xy[j, 0])), int(round(kpts_xy[j, 1])))
                    cv2.line(canvas, p1, p2, (255, 220, 0), 2, cv2.LINE_AA)
            for idx in range(17):
                if kpts_score[idx] >= 0.3:
                    p = (int(round(kpts_xy[idx, 0])), int(round(kpts_xy[idx, 1])))
                    cv2.circle(canvas, p, 3, (0, 255, 120), -1, cv2.LINE_AA)

    status = "OK" if target_box is not None else "LOST"
    hud = f"{label} | t={t_local:.2f}s | conf={conf_str} | {status}"
    cv2.rectangle(canvas, (0, 0), (w, 28), (18, 24, 34), -1)
    cv2.putText(canvas, hud, (8, 19), cv2.FONT_HERSHEY_SIMPLEX, 0.52,
                (120, 255, 150) if target_box is not None else (80, 120, 255), 1, cv2.LINE_AA)
    return canvas


def _default_tracker(fps: float):
    return trackers.ByteTrackTracker(
        frame_rate=fps,
        track_activation_threshold=0.45,
        minimum_consecutive_frames=1,
        high_conf_det_threshold=0.45,
        lost_track_buffer=max(15, int(round(fps))),
    )


def extract_clip_pose(
    clip_path: Path,
    clip_start_sec: float,
    core_offset_start: float,
    core_offset_end: float,
    session_anchors: list[dict],
    out_npz: Path | None,
    *,
    detect_persons,
    estimate_pose,
    tracker_factory=None,
    qa_video_path: Path | None = None,
    label: str = "",
    mask_bystanders: bool = False,
) -> dict:
    """Extract target-only 17-keypoint COCO pose sequence for one video clip."""
    cap = cv2.VideoCapture(str(clip_path))
    if not cap.isOpened():
        raise ValueError(f"클립을 열 수 없습니다: {clip_path}")
    try:
        fps = float(cap.get(cv2.CAP_PROP_FPS) or 0.0)
        if not math.isfinite(fps) or fps <= 1.0:
            fps = 30.0
        width = int(cap.get(cv2.CAP_PROP_FRAME_WIDTH) or 0)
        height = int(cap.get(cv2.CAP_PROP_FRAME_HEIGHT) or 0)
        est_frames = int(cap.get(cv2.CAP_PROP_FRAME_COUNT) or 0)
        est_dur = (est_frames / fps) if est_frames > 0 else 600.0
        if width <= 0 or height <= 0:
            raise ValueError(f"영상 해상도가 올바르지 않습니다: {clip_path}")

        local_anchors = []
        for a in session_anchors or ():
            t_loc = float(a["t"]) - float(clip_start_sec)
            if -6.0 <= t_loc <= est_dur + 6.0:
                local_anchors.append(dict(a, t=t_loc))

        selector = TargetTrackSelector(local_anchors, width, height)
        tracker = (tracker_factory or _default_tracker)(fps)

        ff_proc = None
        qa_tmp = None
        if qa_video_path is not None:
            qa_video_path = Path(qa_video_path)
            qa_video_path.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
            qa_tmp = qa_video_path.with_suffix(".tmp.mp4")
            qa_tmp.unlink(missing_ok=True)
            ff_proc = subprocess.Popen(
                [
                    "ffmpeg", "-y", "-loglevel", "error", "-nostdin",
                    "-f", "rawvideo", "-pix_fmt", "bgr24",
                    "-s", f"{width}x{height}", "-r", f"{fps:.6f}", "-i", "-",
                    "-an", "-c:v", "libx264", "-pix_fmt", "yuv420p",
                    "-preset", "veryfast", "-crf", "22", "-movflags", "+faststart",
                    str(qa_tmp),
                ],
                stdin=subprocess.PIPE,
                stderr=subprocess.PIPE,
            )

        all_kpts, all_scores, all_bbox, all_present, all_times = [], [], [], [], []
        frame_idx = 0
        try:
            while True:
                ok, frame = cap.read()
                if not ok:
                    break
                t_local = frame_idx / fps
                boxes, det_scores = detect_persons(frame)
                if len(boxes) > 0:
                    dets = sv.Detections(
                        xyxy=np.asarray(boxes, dtype=np.float32).reshape(-1, 4),
                        confidence=np.asarray(det_scores, dtype=np.float32).reshape(-1),
                    )
                else:
                    dets = sv.Detections.empty()

                tracked = tracker.update(dets)
                t_boxes = np.asarray(tracked.xyxy, dtype=np.float32).reshape(-1, 4) if len(tracked) else np.empty((0, 4), dtype=np.float32)
                t_ids = tracked.tracker_id if (len(tracked) and tracked.tracker_id is not None) else np.full((len(t_boxes),), -1, dtype=int)

                chosen_idx, anchor_box = selector.select(t_local, t_ids, t_boxes)
                kpts_xy = np.zeros((17, 2), dtype=np.float32)
                kpts_sc = np.zeros((17,), dtype=np.float32)
                target_box = None
                target_tid = None
                if chosen_idx is not None:
                    target_box = t_boxes[chosen_idx]
                    target_tid = int(t_ids[chosen_idx])
                    kpts_xy, kpts_sc = estimate_pose(frame, target_box)
                    all_bbox.append(target_box)
                    all_present.append(True)
                else:
                    all_bbox.append(np.zeros((4,), dtype=np.float32))
                    all_present.append(False)

                all_kpts.append(kpts_xy)
                all_scores.append(kpts_sc)
                all_times.append(t_local)

                if ff_proc is not None and ff_proc.stdin is not None:
                    annotated = _annotate_frame(
                        frame, boxes, target_box, target_tid, anchor_box,
                        kpts_xy if target_box is not None else None,
                        kpts_sc if target_box is not None else None,
                        label, t_local, mask_bystanders,
                    )
                    ff_proc.stdin.write(annotated.tobytes())
                frame_idx += 1
        finally:
            if ff_proc is not None:
                if ff_proc.stdin is not None:
                    ff_proc.stdin.close()
                stderr = b""
                if ff_proc.stderr is not None:
                    stderr = ff_proc.stderr.read()
                    ff_proc.stderr.close()
                rc = ff_proc.wait()
                if rc != 0:
                    if qa_tmp is not None:
                        qa_tmp.unlink(missing_ok=True)
                    raise RuntimeError(f"QA 프리뷰 인코딩 실패: {stderr.decode(errors='ignore')[:200]}")
                if qa_tmp is not None and qa_tmp.is_file():
                    qa_tmp.replace(qa_video_path)
    finally:
        cap.release()

    T = len(all_times)
    if T == 0:
        raise ValueError(f"프레임이 없습니다: {clip_path}")

    kpts_arr = np.stack(all_kpts, axis=0).astype(np.float32)
    scores_arr = np.stack(all_scores, axis=0).astype(np.float32)
    bbox_arr = np.stack(all_bbox, axis=0).astype(np.float32)
    present_arr = np.asarray(all_present, dtype=bool)
    times_arr = np.asarray(all_times, dtype=np.float32)

    kp_img, kp_rel = normalize_pose_sequence(kpts_arr, scores_arr, present_arr, width, height)
    cmask = core_frame_mask(times_arr, core_offset_start, core_offset_end)
    core_frames = int(cmask.sum())
    core_present = present_arr[cmask]
    core_scores = scores_arr[cmask]
    target_coverage = round(float(core_present.mean()), 4) if core_frames > 0 else 0.0
    clip_target_coverage = round(float(present_arr.mean()), 4)
    mean_kpt_score = round(float(core_scores[core_present].mean()), 4) if np.any(core_present) else 0.0

    if out_npz is not None:
        out_npz = Path(out_npz)
        out_npz.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
        with NamedTemporaryFile(dir=out_npz.parent, suffix=".npz", delete=False) as f:
            tmp = Path(f.name)
        try:
            np.savez_compressed(
                tmp,
                keypoints_img=kp_img,
                keypoints_rel=kp_rel,
                target_bbox=bbox_arr,
                target_present=present_arr,
                frame_times=times_arr,
                fps=np.float32(fps),
                width=np.int32(width),
                height=np.int32(height),
                core_offset_start=np.float32(core_offset_start),
                core_offset_end=np.float32(core_offset_end),
                core_frames=np.int32(core_frames),
                mean_kpt_score=np.float32(mean_kpt_score),
                target_coverage=np.float32(target_coverage),
                clip_target_coverage=np.float32(clip_target_coverage),
                id_switches=np.int32(selector.id_switches),
            )
            tmp.replace(out_npz)
        finally:
            tmp.unlink(missing_ok=True)

    return {
        "frames": T,
        "core_frames": core_frames,
        "fps": round(fps, 3),
        "target_coverage": target_coverage,
        "clip_target_coverage": clip_target_coverage,
        "mean_kpt_score": mean_kpt_score,
        "id_switches": int(selector.id_switches),
        "anchor_count": len(local_anchors),
    }


def run_pose_extraction(
    data: Path,
    catalog: dict,
    *,
    session_id: str | None = None,
    limit: int | None = None,
    include_bouts: bool = False,
    qa_per_session: int = 5,
    mode: str = "balanced",
    device: str = "auto",
    det_model: str | None = None,
    pose_model: str | None = None,
    mask_bystanders: bool = False,
    force: bool = False,
    detect_persons=None,
    estimate_pose=None,
    tracker_factory=None,
) -> dict:
    """Extract poses for ready sessions in ``catalog`` and render ~5% QA previews."""
    os.umask(0o077)
    data = Path(data)
    ready_items = [
        item for item in sorted(
            catalog.values(),
            key=lambda x: (x.get("sort", 0), x.get("record_id", 0), x["session_id"]),
            reverse=True,
        )
        if item.get("status") == "ready" and (session_id is None or item["session_id"] == session_id)
    ]
    if limit is not None:
        ready_items = ready_items[:limit]
    if not ready_items:
        return {"sessions": 0, "clips_processed": 0, "bouts_processed": 0, "qa_created": 0}

    used_device = "mock"
    spec = DEFAULT_MODELS.get(mode) or DEFAULT_MODELS["balanced"]
    pose_sig = {
        "pose_version": POSE_SCHEMA_VERSION,
        "mode": mode,
        "det_model": det_model or spec["det"],
        "pose_model": pose_model or spec["pose"],
    }
    qa_sig = {**pose_sig, "mask_bystanders": bool(mask_bystanders)}
    if detect_persons is None or estimate_pose is None:
        detect_persons, estimate_pose, used_device = build_models(
            mode=mode, device=device, det_model=det_model, pose_model=pose_model,
        )

    total_clips = 0
    total_bouts = 0
    total_qa = 0
    for item in ready_items:
        sid = item["session_id"]
        sess_dir = data / "sessions" / sid
        rows = _read_json(sess_dir / "rows.json")
        if not isinstance(rows, list) or not rows:
            continue
        tracking_doc = _read_json(sess_dir / "tracking.json")
        anchors = tracking_doc.get("anchors") if isinstance(tracking_doc, dict) else []
        if not isinstance(anchors, list):
            anchors = []

        index_path = sess_dir / "pose_index.json"
        existing = _read_json(index_path) if (index_path.is_file() and not force) else {}
        clips_idx = dict((existing.get("clips") if isinstance(existing, dict) else None) or {})
        bouts_idx = dict((existing.get("bouts") if isinstance(existing, dict) else None) or {})

        print(f"[pose] {item.get('day', '')} {sid} · 클립 {len(rows)}개 · 앵커 {len(anchors)}개 · device={used_device}", flush=True)
        qa_candidates = []
        for row in rows:
            rid = row["id"]
            clip_rel = row["clip"]
            clip_path = data / clip_rel
            if not clip_path.is_file():
                continue
            key = Path(clip_rel).stem
            pose_rel = f"sessions/{sid}/poses/{key}.npz"
            pose_path = data / pose_rel
            if pose_path.is_file() and rid in clips_idx and clips_idx[rid].get("pose_sig") == pose_sig and not force:
                meta = clips_idx[rid]
            else:
                clip_start = float(row.get("clip_start_sec", row["start_sec"]))
                core_off_s = float(row.get("core_offset_start", 0.0))
                core_off_e = float(row.get("core_offset_end", row["seconds"]))
                meta = extract_clip_pose(
                    clip_path, clip_start, core_off_s, core_off_e, anchors, pose_path,
                    detect_persons=detect_persons, estimate_pose=estimate_pose,
                    tracker_factory=tracker_factory,
                )
                meta["pose_file"] = pose_rel
                meta["qa_preview"] = ""
                meta["pose_sig"] = dict(pose_sig)
                clips_idx[rid] = meta
                total_clips += 1
            qa_candidates.append(dict(
                id=rid,
                key=key,
                movement=row.get("movement", ""),
                clip_path=clip_path,
                clip_start_sec=float(row.get("clip_start_sec", row["start_sec"])),
                core_offset_start=float(row.get("core_offset_start", 0.0)),
                core_offset_end=float(row.get("core_offset_end", row["seconds"])),
                target_coverage=meta.get("target_coverage", 0.0),
                mean_kpt_score=meta.get("mean_kpt_score", 0.0),
            ))

        selected_qa = select_qa_clips(qa_candidates, max_qa=qa_per_session) if (qa_per_session > 0 and qa_candidates) else []
        selected_ids = {cand["id"] for cand in selected_qa}
        # Unlink stale QA preview pointers when selection shrinks or qa_sig changes (keep files on disk).
        for rid, entry in clips_idx.items():
            if not isinstance(entry, dict):
                continue
            if rid not in selected_ids or entry.get("qa_sig") != qa_sig:
                entry["qa_preview"] = ""
                entry.pop("qa_sig", None)
        for cand in selected_qa:
            qa_rel = f"qa_previews/{sid}_{cand['key']}.mp4"
            qa_path = data / qa_rel
            if qa_path.is_file() and clips_idx[cand["id"]].get("qa_preview") == qa_rel and clips_idx[cand["id"]].get("qa_sig") == qa_sig and not force:
                continue
            extract_clip_pose(
                cand["clip_path"], cand["clip_start_sec"],
                cand["core_offset_start"], cand["core_offset_end"],
                anchors, None,
                detect_persons=detect_persons, estimate_pose=estimate_pose,
                tracker_factory=tracker_factory,
                qa_video_path=qa_path,
                label=cand["movement"],
                mask_bystanders=mask_bystanders,
            )
            clips_idx[cand["id"]]["qa_preview"] = qa_rel
            clips_idx[cand["id"]]["qa_sig"] = dict(qa_sig)
            total_qa += 1

        if include_bouts and (sess_dir / "bouts.json").is_file():
            bout_doc = _read_json(sess_dir / "bouts.json")
            bouts_list = list((bout_doc.get("bouts") if isinstance(bout_doc, dict) else None) or [])
            for b_idx, bout in enumerate(bouts_list, 1):
                bid = bout["id"]
                clip_path = data / bout["clip"]
                if not clip_path.is_file():
                    continue
                pose_rel = f"sessions/{sid}/poses/bouts/{bid}.npz"
                pose_path = data / pose_rel
                if pose_path.is_file() and bid in bouts_idx and bouts_idx[bid].get("pose_sig") == pose_sig and not force:
                    continue
                dur = float(bout.get("clip_end_sec", 0.0)) - float(bout.get("clip_start_sec", 0.0))
                print(f"  [bout {b_idx}/{len(bouts_list)}] {bid} ({dur:.1f}s)", flush=True)
                meta = extract_clip_pose(
                    clip_path,
                    float(bout["clip_start_sec"]),
                    float(bout["core_offset_start"]),
                    float(bout["core_offset_end"]),
                    anchors,
                    pose_path,
                    detect_persons=detect_persons,
                    estimate_pose=estimate_pose,
                    tracker_factory=tracker_factory,
                )
                meta["pose_file"] = pose_rel
                meta["pose_sig"] = dict(pose_sig)
                bouts_idx[bid] = meta
                total_bouts += 1

        _write_json(index_path, {
            "version": 1,
            "mode": mode,
            "device": used_device,
            "clips": clips_idx,
            "bouts": bouts_idx,
        })

    return {
        "sessions": len(ready_items),
        "clips_processed": total_clips,
        "bouts_processed": total_bouts,
        "qa_created": total_qa,
    }
