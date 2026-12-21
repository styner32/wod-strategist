"""Offline zero-cost Shadow comparator for local temporal and counter models.

Compares local PyTorch/ONNX models side-by-side against Gemini auto-detected
candidates, Web confirmed records, and human-reviewed decisions without making
any API calls or mutating ``train/data/``.
"""

from __future__ import annotations

import json
from collections import Counter
from pathlib import Path
from tempfile import NamedTemporaryFile

import numpy as np
import torch

import counter as counter_mod
import temporal as temporal_mod

DEFAULT_THRESHOLDS = (0.70, 0.80, 0.85, 0.90, 0.95)
MIN_UNSEEN_READY_SAMPLES = 5
MIN_UNSEEN_READY_COV_85 = 0.70


def _read_json(path: Path) -> dict:
    if not path.is_file():
        return {}
    return json.loads(path.read_text(encoding="utf-8"))


def _write_json_atomic(path: Path, payload: dict) -> None:
    path = Path(path)
    path.parent.mkdir(parents=True, exist_ok=True)
    raw = json.dumps(payload, ensure_ascii=False, allow_nan=False, indent=2)
    tmp_path = None
    try:
        with NamedTemporaryFile("w", encoding="utf-8", dir=path.parent, suffix=".tmp", delete=False) as f:
            f.write(raw)
            tmp_path = Path(f.name)
        tmp_path.replace(path)
        tmp_path = None
    finally:
        if tmp_path is not None:
            tmp_path.unlink(missing_ok=True)


def _is_rest_label(label: str) -> bool:
    return str(label or "").strip().casefold() in ("rest", "휴식")


def _canonical_movement(label: str) -> str:
    cleaned = str(label or "").strip()
    return "Rest" if _is_rest_label(cleaned) else cleaned


def _is_original_rest_candidate(row: dict) -> bool:
    if row.get("rest_source"):
        return True
    orig = str(row.get("original_movement") or "").strip()
    if orig:
        return _is_rest_label(orig)
    mov = str(row.get("movement") or "").strip()
    if mov:
        return _is_rest_label(mov)
    return row.get("sample_kind") == "rest"


def _is_valid_temporal_cv(cv: dict) -> bool:
    return (
        isinstance(cv, dict)
        and cv.get("evaluated") is True
        and isinstance(cv.get("exercise_scored"), int)
        and not isinstance(cv.get("exercise_scored"), bool)
        and cv["exercise_scored"] > 0
    )


def _load_temporal_runtime(
    model_dir: Path,
    *,
    preview: bool,
    use_onnx: bool,
) -> dict | None:
    mode = "preview" if preview else "reviewed"
    folder = Path(model_dir)
    meta = _read_json(folder / f"temporal_{mode}.json")
    if not meta or not temporal_mod.is_compatible_model(meta):
        return None
    classes = list(meta.get("classes") or ())
    if len(classes) < 2:
        return None
    if use_onnx:
        import onnxruntime as ort

        onnx_path = temporal_mod._resolve_onnx_path(folder, mode, meta)
        if onnx_path is None:
            raise ValueError(f"temporal_{mode} ONNX 파일이 없습니다. --no-onnx 없이 재학습하세요.")
        sess = ort.InferenceSession(str(onnx_path), providers=["CPUExecutionProvider"])
        return {
            "mode": mode,
            "meta": meta,
            "classes": classes,
            "backend": "onnx",
            "ort_sess": sess,
            "model": None,
        }
    artifacts = meta.get("artifacts") if isinstance(meta.get("artifacts"), dict) else {}
    pt_name = str(artifacts.get("pt") or f"temporal_{mode}.pt").strip()
    pt_path = folder / pt_name
    if not pt_path.is_file():
        return None
    ckpt = torch.load(pt_path, map_location="cpu", weights_only=True)
    model = temporal_mod.TemporalMotionNet(len(classes))
    model.load_state_dict(ckpt["state_dict"])
    model.eval()
    return {
        "mode": mode,
        "meta": meta,
        "classes": classes,
        "backend": "torch",
        "ort_sess": None,
        "model": model,
    }


def _load_counter_runtime_optional(
    model_dir: Path,
    *,
    preview: bool,
    use_onnx: bool,
) -> dict | None:
    mode = "preview" if preview else "reviewed"
    folder = Path(model_dir)
    meta = _read_json(folder / f"counter_{mode}.json")
    if not meta or not meta.get("classes") or not counter_mod.is_compatible_model(meta):
        return None
    return counter_mod.load_counter_runtime(folder, preview=preview, use_onnx=use_onnx)


def _summarize_clip_subset(
    records: list[dict],
    thresholds: tuple[float, ...],
) -> dict:
    # Gemini baseline on non-Rest candidates.
    ex_candidates = [rec for rec in records if not rec["is_rest_candidate"]]
    gem_exact = sum(1 for rec in ex_candidates if rec["decision"] == "accept" and not rec["relabeled"])
    gem_relabeled = sum(1 for rec in ex_candidates if rec["decision"] == "accept" and rec["relabeled"])
    gem_rejected = sum(1 for rec in ex_candidates if rec["decision"] == "reject")
    gem_total = len(ex_candidates)
    gem_precision = round(gem_exact / gem_total, 4) if gem_total else None

    # Local TCN on supported accepted clips.
    sup_accepted = [rec for rec in records if rec["decision"] == "accept" and rec["supported"]]
    sup_n = len(sup_accepted)
    sup_correct = sum(1 for rec in sup_accepted if rec["pred"] == rec["true_movement"])
    sup_gem_agree = sum(1 for rec in sup_accepted if rec["pred"] == rec["original_movement"])
    relabel_recs = [rec for rec in sup_accepted if rec["relabeled"]]
    relabel_caught = sum(1 for rec in relabel_recs if rec["pred"] == rec["true_movement"])

    # Reject-trap check on human-rejected non-Rest candidates.
    rej_ex = [rec for rec in ex_candidates if rec["decision"] == "reject"]
    rej_total = len(rej_ex)
    rej_pred_rest = sum(1 for rec in rej_ex if _is_rest_label(rec["pred"]))
    rej_fp_85 = sum(1 for rec in rej_ex if not _is_rest_label(rec["pred"]) and rec["conf"] >= 0.85)

    calibration = []
    for tau in thresholds:
        passed = [rec for rec in sup_accepted if rec["conf"] >= tau]
        p_n = len(passed)
        p_correct = sum(1 for rec in passed if rec["pred"] == rec["true_movement"])
        p_gem_agree = sum(1 for rec in passed if rec["pred"] == rec["original_movement"])
        p_rej_fp = sum(1 for rec in rej_ex if not _is_rest_label(rec["pred"]) and rec["conf"] >= tau)
        calibration.append({
            "threshold": round(float(tau), 2),
            "count": p_n,
            "coverage": round(p_n / sup_n, 4) if sup_n else None,
            "accuracy": round(p_correct / p_n, 4) if p_n else None,
            "gemini_agree_rate": round(p_gem_agree / p_n, 4) if p_n else None,
            "rejected_ex_fp": p_rej_fp,
        })

    return {
        "total_reviewed": len(records),
        "gemini": {
            "total_candidates": gem_total,
            "gemini_exact_accept": gem_exact,
            "human_relabeled": gem_relabeled,
            "human_rejected": gem_rejected,
            "gemini_precision": gem_precision,
        },
        "local": {
            "supported_accepted": sup_n,
            "accuracy": round(sup_correct / sup_n, 4) if sup_n else None,
            "gemini_agreement": round(sup_gem_agree / sup_n, 4) if sup_n else None,
            "relabel_total": len(relabel_recs),
            "relabel_caught": relabel_caught,
        },
        "reject_trap": {
            "rejected_total": rej_total,
            "predicted_rest": rej_pred_rest,
            "high_conf_ex_fp_85": rej_fp_85,
        },
        "calibration": calibration,
    }


def _extract_cv_f1_map(cv: dict) -> dict[str, float]:
    per_class = cv.get("per_class")
    out: dict[str, float] = {}
    if isinstance(per_class, dict):
        for name, stats in per_class.items():
            if isinstance(stats, dict) and isinstance(stats.get("f1"), (int, float)):
                out[str(name)] = float(stats["f1"])
    return out


def _movement_binary_metrics(
    pool: list[dict],
    mov: str,
    *,
    threshold: float = 0.85,
) -> dict:
    pos_recs = [rec for rec in pool if rec["decision"] == "accept" and rec["true_movement"] == mov]
    neg_recs = [rec for rec in pool if not (rec["decision"] == "accept" and rec["true_movement"] == mov)]
    n_pos = len(pos_recs)
    n_neg = len(neg_recs)
    pos_pass_85 = [rec for rec in pos_recs if rec["conf"] >= threshold]
    tp_85 = sum(1 for rec in pos_pass_85 if rec["pred"] == mov)
    fp_85 = sum(1 for rec in neg_recs if rec["pred"] == mov and rec["conf"] >= threshold)
    pred_pos_85 = tp_85 + fp_85
    cov_85 = round(len(pos_pass_85) / n_pos, 4) if n_pos else None
    acc_85 = round(tp_85 / len(pos_pass_85), 4) if pos_pass_85 else None
    recall_85 = round(tp_85 / n_pos, 4) if n_pos else None
    precision_85 = round(tp_85 / pred_pos_85, 4) if pred_pos_85 > 0 else None
    if precision_85 is not None and recall_85 is not None and (precision_85 + recall_85) > 0:
        f1_85 = round(2.0 * precision_85 * recall_85 / (precision_85 + recall_85), 4)
    elif n_pos > 0 and pred_pos_85 > 0:
        f1_85 = 0.0
    else:
        f1_85 = None
    shadow_acc = round(sum(1 for rec in pos_recs if rec["pred"] == mov) / n_pos, 4) if n_pos else None
    return {
        "pos_n": n_pos,
        "neg_n": n_neg,
        "shadow_acc": shadow_acc,
        "cov_85": cov_85,
        "acc_85": acc_85,
        "precision_85": precision_85,
        "recall_85": recall_85,
        "f1_85": f1_85,
        "tp_85": tp_85,
        "fp_85": fp_85,
    }


def _evaluate_temporal_shadow(
    rows: list[dict],
    data_dir: Path,
    pose_by_id: dict,
    runtime: dict,
    *,
    thresholds: tuple[float, ...] = DEFAULT_THRESHOLDS,
    batch_size: int = 128,
) -> dict:
    meta = runtime["meta"]
    classes = list(runtime["classes"])
    class_set = set(classes)
    backend = str(runtime["backend"])
    raw_trained = meta.get("trained_sample_ids")
    has_provenance = isinstance(raw_trained, list) and len(raw_trained) > 0
    trained_ids = {str(x) for x in raw_trained} if has_provenance else set()
    raw_trained_sessions = meta.get("trained_sessions")
    if isinstance(raw_trained_sessions, dict) and raw_trained_sessions:
        trained_session_ids = {str(s) for s in raw_trained_sessions}
        trained_days = {
            str(v.get("day") or "").strip()
            for v in raw_trained_sessions.values()
            if isinstance(v, dict)
        } - {""}
        has_day_provenance = len(trained_days) > 0
    elif has_provenance and trained_ids <= {str(r.get("id") or "") for r in rows}:
        trained_days = {
            str(r.get("day") or "").strip()
            for r in rows
            if str(r.get("id") or "") in trained_ids
        } - {""}
        trained_session_ids = {
            str(r.get("session_id") or "").strip()
            for r in rows
            if str(r.get("id") or "") in trained_ids
        } - {""}
        has_day_provenance = len(trained_days) > 0
    else:
        trained_session_ids = set()
        trained_days = set()
        has_day_provenance = False
    min_cov = float((meta.get("config") or {}).get("min_coverage", 0.2))

    skipped_pending = 0
    skipped_no_pose = 0
    items: list[tuple[dict, dict]] = []
    for row in rows:
        dec = row.get("decision", "pending")
        if dec not in ("accept", "reject"):
            skipped_pending += 1
            continue
        rid = row.get("id")
        pose_file = (pose_by_id.get(rid) or {}).get("pose_file", "")
        if not rid or not pose_file:
            skipped_no_pose += 1
            continue
        tensors = temporal_mod.load_clip_tensors(row, data_dir, pose_file, min_coverage=min_cov)
        if tensors is None:
            skipped_no_pose += 1
            continue
        items.append((row, tensors))

    records: list[dict] = []
    step = max(1, int(batch_size))
    for start in range(0, len(items), step):
        chunk = items[start:start + step]
        xp = np.stack([t["x_pose"] for _, t in chunk], axis=0).astype(np.float32)
        xa = np.stack([t["x_acc"] for _, t in chunk], axis=0).astype(np.float32)
        xh = np.asarray([float(t["has_acc"]) for _, t in chunk], dtype=np.float32)
        if backend == "onnx":
            logits_batch = runtime["ort_sess"].run(None, {"x_pose": xp, "x_acc": xa, "has_acc": xh})[0]
        else:
            with torch.no_grad():
                logits_batch = runtime["model"](
                    torch.from_numpy(xp), torch.from_numpy(xa), torch.from_numpy(xh),
                ).numpy()
        for (row, _), logits in zip(chunk, logits_batch):
            shifted = logits - logits.max()
            probs = np.exp(shifted)
            probs /= np.maximum(probs.sum(), 1e-8)
            i1 = int(np.argmax(probs))
            true_mov = _canonical_movement(row.get("movement") or "")
            orig_mov = _canonical_movement(row.get("original_movement") or true_mov)
            rid = str(row["id"])
            sid = str(row.get("session_id") or "")
            day = str(row.get("day") or "").strip()
            records.append({
                "id": rid,
                "session_id": sid,
                "day": day,
                "decision": str(row.get("decision") or ""),
                "true_movement": true_mov,
                "original_movement": orig_mov,
                "relabeled": bool(row.get("relabeled")) or (orig_mov != true_mov),
                "is_rest_candidate": _is_original_rest_candidate(row),
                "supported": true_mov in class_set,
                "pred": classes[i1],
                "conf": round(float(probs[i1]), 4),
                "trained": (rid in trained_ids) if has_provenance else None,
                "unseen_session": (bool(sid) and sid not in trained_session_ids) if has_day_provenance else None,
                "unseen_day": (
                    bool(day) and day not in trained_days and (not trained_session_ids or sid not in trained_session_ids)
                ) if has_day_provenance else None,
            })

    unseen_recs = [rec for rec in records if rec["trained"] is False] if has_provenance else []
    trained_recs = [rec for rec in records if rec["trained"] is True] if has_provenance else []
    unseen_day_recs = [rec for rec in unseen_recs if rec["unseen_day"] is True]
    same_day_unseen_count = len(unseen_recs) - len(unseen_day_recs)

    cv = ((meta.get("evaluation") or {}).get("cross_day_group_kfold") or {})
    cv_valid = _is_valid_temporal_cv(cv)
    cv_f1_map = _extract_cv_f1_map(cv) if cv_valid else {}
    collected_days_by_mov: dict[str, set[str]] = {}
    collected_samples_by_mov: Counter[str] = Counter()
    for row in rows:
        if row.get("decision") != "accept":
            continue
        mov = _canonical_movement(row.get("movement") or "")
        if not mov or _is_rest_label(mov):
            continue
        collected_samples_by_mov[mov] += 1
        row_day = str(row.get("day") or "").strip()
        if row_day:
            collected_days_by_mov.setdefault(mov, set()).add(row_day)

    eval_days_by_mov: dict[str, set[str]] = {}
    eval_samples_by_mov: Counter[str] = Counter()
    for rec in records:
        if rec["decision"] != "accept":
            continue
        mov = rec["true_movement"]
        if not mov or _is_rest_label(mov):
            continue
        eval_samples_by_mov[mov] += 1
        if rec["day"]:
            eval_days_by_mov.setdefault(mov, set()).add(rec["day"])

    provenance_ok = has_provenance and has_day_provenance
    per_movement = []
    for mov in sorted(c for c in classes if not _is_rest_label(c)):
        eval_days = len(eval_days_by_mov.get(mov, ()))
        eval_samples = int(eval_samples_by_mov.get(mov, 0))
        collected_days = len(collected_days_by_mov.get(mov, ()))
        collected_samples = int(collected_samples_by_mov.get(mov, 0))
        cv_f1 = cv_f1_map.get(mov)
        u_all_mov = [rec for rec in unseen_recs if rec["decision"] == "accept" and rec["true_movement"] == mov]
        u_day_mov = [rec for rec in unseen_day_recs if rec["decision"] == "accept" and rec["true_movement"] == mov]
        u_n = len(u_all_mov)
        u_day_n = len(u_day_mov)
        same_day_unseen_n = u_n - u_day_n

        if provenance_ok and u_day_n >= 3:
            scope = "unseen_day"
            pool = unseen_day_recs
        elif has_provenance and u_n >= 3:
            scope = "unseen_same_day"
            pool = unseen_recs
        else:
            scope = "in_sample"
            pool = records
        scoped_metrics = _movement_binary_metrics(pool, mov)
        u_day = _movement_binary_metrics(unseen_day_recs, mov)

        has_negatives = u_day["neg_n"] >= 1
        u_day_sufficient = provenance_ok and u_day["pos_n"] >= MIN_UNSEEN_READY_SAMPLES and has_negatives
        u_day_ready = (
            u_day_sufficient
            and u_day["cov_85"] is not None and u_day["cov_85"] >= MIN_UNSEEN_READY_COV_85
            and u_day["acc_85"] is not None and u_day["acc_85"] >= 0.90
            and u_day["precision_85"] is not None and u_day["precision_85"] >= 0.90
            and u_day["f1_85"] is not None and u_day["f1_85"] >= 0.85
        )
        cv_blocked_by_unseen_fp = (
            u_day["fp_85"] > 0
            and u_day["precision_85"] is not None
            and u_day["precision_85"] < 0.90
        )
        cv_ready = (
            provenance_ok
            and cv_valid
            and cv_f1 is not None
            and cv_f1 >= 0.85
            and not u_day_sufficient
            and not cv_blocked_by_unseen_fp
        )
        if eval_days >= 2 and eval_samples >= 20 and (u_day_ready or cv_ready):
            readiness = "ready"
            readiness_reason = ""
        elif eval_days >= 2 and eval_samples >= 10:
            readiness = "watch"
            if not provenance_ok:
                readiness_reason = "학습 이력 미확인"
            elif u_day["pos_n"] >= MIN_UNSEEN_READY_SAMPLES and not has_negatives:
                readiness_reason = "비교 대조 표본 부족"
            elif (u_day_sufficient and not u_day_ready) or cv_blocked_by_unseen_fp:
                readiness_reason = "오탐 과다(정밀도/F1 미달)"
            else:
                readiness_reason = "새 운동일 미학습/CV 근거 부족"
        else:
            readiness = "needs_data"
            readiness_reason = "평가 가능 일수·표본 부족"

        per_movement.append({
            "movement": mov,
            "days": eval_days,
            "samples": eval_samples,
            "eval_days": eval_days,
            "eval_samples": eval_samples,
            "collected_days": collected_days,
            "collected_samples": collected_samples,
            "cv_f1": round(cv_f1, 4) if cv_f1 is not None else None,
            "shadow_scope": scope,
            "shadow_n": scoped_metrics["pos_n"],
            "shadow_acc": scoped_metrics["shadow_acc"],
            "cov_85": scoped_metrics["cov_85"],
            "acc_85": scoped_metrics["acc_85"],
            "precision_85": scoped_metrics["precision_85"],
            "recall_85": scoped_metrics["recall_85"],
            "f1_85": scoped_metrics["f1_85"],
            "fp_85": scoped_metrics["fp_85"],
            "neg_n": scoped_metrics["neg_n"],
            "unseen_n": u_n,
            "unseen_day_n": u_day_n,
            "same_day_unseen_n": same_day_unseen_n,
            "readiness": readiness,
            "readiness_reason": readiness_reason,
        })

    return {
        "mode": runtime["mode"],
        "backend": backend,
        "classes": classes,
        "provenance_known": has_provenance,
        "day_provenance_known": has_day_provenance,
        "cv_valid": cv_valid,
        "skipped_pending": skipped_pending,
        "skipped_no_pose": skipped_no_pose,
        "unseen_count": len(unseen_recs),
        "unseen_day_count": len(unseen_day_recs),
        "same_day_unseen_count": same_day_unseen_count,
        "trained_count": len(trained_recs),
        "unseen": _summarize_clip_subset(unseen_recs, thresholds),
        "unseen_day": _summarize_clip_subset(unseen_day_recs, thresholds),
        "all": _summarize_clip_subset(records, thresholds),
        "per_movement": per_movement,
        "cross_day_cv": {
            "evaluated": bool(cv.get("evaluated")),
            "valid": cv_valid,
            "folds": cv.get("folds"),
            "accuracy": cv.get("accuracy") if cv_valid else None,
            "macro_f1": cv.get("macro_f1") if cv_valid else None,
            "exercise_macro_f1": cv.get("exercise_macro_f1") if cv_valid else None,
            "scored": cv.get("scored"),
            "exercise_scored": cv.get("exercise_scored"),
            "rest_scored": cv.get("rest_scored"),
        },
    }


def _merge_spans(spans: list[tuple[float, float]]) -> list[tuple[float, float]]:
    if not spans:
        return []
    ordered = sorted(spans)
    merged = [ordered[0]]
    for sp_s, sp_e in ordered[1:]:
        if sp_s <= merged[-1][1] + 1e-3:
            merged[-1] = (merged[-1][0], max(merged[-1][1], sp_e))
        else:
            merged.append((sp_s, sp_e))
    return merged


def _summarize_bout_subset(bouts: list[dict]) -> dict:
    n = len(bouts)
    if n == 0:
        return {
            "bout_count": 0,
            "local_rep_mae": None,
            "local_within_1_rate": None,
            "local_exact_rate": None,
            "gemini_raw_rep_mae": None,
            "local_total_reps": 0,
            "gemini_raw_total_reps": 0,
            "human_accepted_total_reps": 0,
        }
    local_errs = [abs(b["local_reps"] - b["human_accepted_reps"]) for b in bouts]
    gem_errs = [abs(b["gemini_raw_reps"] - b["human_accepted_reps"]) for b in bouts]
    return {
        "bout_count": n,
        "local_rep_mae": round(sum(local_errs) / n, 4),
        "local_within_1_rate": round(sum(1 for e in local_errs if e <= 1) / n, 4),
        "local_exact_rate": round(sum(1 for e in local_errs if e == 0) / n, 4),
        "gemini_raw_rep_mae": round(sum(gem_errs) / n, 4),
        "local_total_reps": sum(b["local_reps"] for b in bouts),
        "gemini_raw_total_reps": sum(b["gemini_raw_reps"] for b in bouts),
        "human_accepted_total_reps": sum(b["human_accepted_reps"] for b in bouts),
    }


def _evaluate_counter_shadow(
    rows: list[dict],
    data_dir: Path,
    catalog: dict,
    bout_poses_by_sid: dict,
    runtime: dict,
    *,
    session_id: str | None = None,
) -> dict:
    meta = runtime["meta"]
    mode = str(runtime["mode"])
    preview = mode == "preview"
    use_onnx = runtime["backend"] == "onnx"
    rows_by_sid: dict[str, list[dict]] = {}
    for row in rows:
        rows_by_sid.setdefault(row["session_id"], []).append(row)

    ready_items = [
        item for item in catalog.values()
        if item.get("status") == "ready"
        and item.get("session_id") in bout_poses_by_sid
        and (session_id is None or item.get("session_id") == session_id)
    ]
    ready_items.sort(key=lambda x: (str(x.get("day") or ""), str(x.get("session_id") or "")))

    raw_trained = meta.get("trained_bout_ids")
    has_provenance = isinstance(raw_trained, list) and len(raw_trained) > 0
    bout_records: list[dict] = []
    session_summaries: list[dict] = []
    skipped_pending_bouts = 0
    skipped_no_pose_bouts = 0

    for item in ready_items:
        sid = str(item["session_id"])
        day = str(item.get("day") or "")
        bout_doc = _read_json(data_dir / "sessions" / sid / "bouts.json")
        bouts = list((bout_doc.get("bouts") if isinstance(bout_doc, dict) else None) or [])
        if not bouts:
            continue
        ownership = counter_mod.compute_bout_ownership(bouts)
        pose_map = bout_poses_by_sid.get(sid) or {}
        sess_rows = rows_by_sid.get(sid, [])

        sess_local = 0
        sess_gem_raw = 0
        sess_accepted = 0
        sess_eval_bouts = 0
        sess_untrained_bouts = 0
        sess_spans: list[tuple[float, float]] = []
        confirmed_by_id: dict = {}

        for bout in bouts:
            bid = str(bout.get("id") or "")
            if not bid:
                continue
            pose_file = (pose_map.get(bid) or {}).get("pose_file", "")
            if not pose_file:
                skipped_no_pose_bouts += 1
                continue
            own_tuple = ownership.get(bid)
            clip_start = float(bout.get("clip_start_sec", 0.0))
            if own_tuple is not None:
                own_s, own_e, end_inc = own_tuple
            else:
                own_s = float(bout.get("owner_start_sec", bout.get("start_sec", clip_start)))
                own_e = float(bout.get("owner_end_sec", bout.get("end_sec", clip_start)))
                end_inc = True
            own_ls = round(own_s - clip_start, 6)
            own_le = round(own_e - clip_start, 6)

            try:
                res = counter_mod.predict_bout(
                    bout, data_dir, pose_file, data_dir / "models",
                    session_id=sid, preview=preview, use_onnx=use_onnx,
                    session_rows=sess_rows, owner_span=own_tuple,
                    runtime=runtime,
                )
            except ValueError:
                skipped_no_pose_bouts += 1
                continue

            if res.get("pending_reps", 0) > 0:
                skipped_pending_bouts += 1
                continue

            resolved = counter_mod.resolve_bout_reps(bout, sess_rows)
            gem_raw_reps = 0
            for r in resolved:
                mid = 0.5 * (float(r["local_start_sec"]) + float(r["local_end_sec"]))
                if not counter_mod._in_owner_span(mid, own_ls, own_le, end_inc):
                    continue
                orig_mov = _canonical_movement(r.get("original_movement", r.get("movement", "")))
                if not orig_mov or _is_rest_label(orig_mov):
                    continue
                if r.get("decision") == "pending":
                    continue
                gem_raw_reps += 1

            local_reps = int(res.get("total_reps", 0))
            accepted_reps = int(res.get("accepted_total_reps", res.get("true_total_reps", 0)))
            t_state = res.get("trained_state")
            trained_flag = (
                True if t_state == "trained" else False if t_state == "untrained" else None
            ) if has_provenance else None

            bout_records.append({
                "session_id": sid,
                "day": day,
                "bout_id": bid,
                "trained": trained_flag,
                "local_reps": local_reps,
                "gemini_raw_reps": gem_raw_reps,
                "human_accepted_reps": accepted_reps,
            })
            sess_local += local_reps
            sess_gem_raw += gem_raw_reps
            sess_accepted += accepted_reps
            sess_eval_bouts += 1
            if trained_flag is False:
                sess_untrained_bouts += 1
            sess_spans.append((float(own_s), float(own_e)))
            for rec in res.get("confirmed_records") or ():
                rid = rec.get("id")
                if rid is not None:
                    confirmed_by_id.setdefault(rid, rec)

        if sess_eval_bouts == 0:
            continue

        merged_spans = _merge_spans(sess_spans)
        web_confirmed_reps = 0
        has_confirmed = False
        excluded_partial = 0
        for rec in confirmed_by_id.values():
            mov = str(rec.get("movement") or "").strip()
            reps_val = rec.get("reps")
            if rec.get("outcome") != "completed" or not mov or not isinstance(reps_val, (int, float)) or isinstance(reps_val, bool):
                continue
            rs, re_ = rec.get("start_sec"), rec.get("end_sec")
            has_bounds = (
                isinstance(rs, (int, float)) and not isinstance(rs, bool)
                and isinstance(re_, (int, float)) and not isinstance(re_, bool)
            )
            if has_bounds:
                covered = any(ms <= float(rs) + 1e-3 and float(re_) <= me + 1e-3 for ms, me in merged_spans)
            else:
                covered = True
            if covered:
                web_confirmed_reps += int(reps_val)
                has_confirmed = True
            else:
                excluded_partial += 1

        session_summaries.append({
            "session_id": sid,
            "day": day,
            "title": str(item.get("title") or ""),
            "bouts": sess_eval_bouts,
            "untrained_bouts": sess_untrained_bouts,
            "local_reps": sess_local,
            "gemini_raw_reps": sess_gem_raw,
            "human_accepted_reps": sess_accepted,
            "web_confirmed_reps": web_confirmed_reps if has_confirmed else None,
            "excluded_partial_confirmed": excluded_partial,
        })

    untrained_bouts = [b for b in bout_records if b["trained"] is False]
    trained_bouts = [b for b in bout_records if b["trained"] is True]
    cv = ((meta.get("evaluation") or {}).get("cross_day_group_kfold") or {})
    return {
        "mode": mode,
        "backend": str(runtime["backend"]),
        "classes": list(runtime["classes"]),
        "provenance_known": has_provenance,
        "skipped_pending_bouts": skipped_pending_bouts,
        "skipped_no_pose_bouts": skipped_no_pose_bouts,
        "untrained": _summarize_bout_subset(untrained_bouts),
        "trained": _summarize_bout_subset(trained_bouts),
        "all": _summarize_bout_subset(bout_records),
        "sessions": session_summaries,
        "cross_day_cv": {
            "evaluated": bool(cv.get("evaluated")),
            "folds": cv.get("folds"),
            "planned_folds": cv.get("planned_folds"),
            "skipped_folds": cv.get("skipped_folds"),
            "bout_count": cv.get("bout_count"),
            "rep_mae": cv.get("rep_mae"),
            "within_1_rate": cv.get("within_1_rate"),
            "timing_f1": cv.get("timing_f1"),
            "masked_false_positives": cv.get("masked_false_positives"),
        },
    }


def evaluate_shadow(
    rows: list[dict],
    data_dir: Path,
    catalog: dict,
    pose_by_id: dict,
    bout_poses_by_sid: dict,
    model_dir: Path,
    *,
    session_id: str | None = None,
    preview: bool = False,
    use_onnx: bool = False,
    thresholds: tuple[float, ...] = DEFAULT_THRESHOLDS,
    out_path: Path | None = None,
) -> dict:
    """Evaluate local temporal and counter models offline against Gemini and human truth."""
    data_dir = Path(data_dir)
    model_dir = Path(model_dir)
    mode = "preview" if preview else "reviewed"
    if session_id and session_id not in catalog:
        raise ValueError(f"카탈로그에서 세션을 찾을 수 없습니다: {session_id}")

    t_rt = _load_temporal_runtime(model_dir, preview=preview, use_onnx=use_onnx)
    c_rt = _load_counter_runtime_optional(model_dir, preview=preview, use_onnx=use_onnx)
    if t_rt is None and c_rt is None:
        flag = " --preview" if preview else ""
        raise ValueError(
            f"호환되는 {mode} 로컬 모델이 없습니다. train-temporal{flag} 또는 train-counter{flag}를 먼저 실행하세요."
        )

    scoped_rows = [r for r in rows if session_id is None or r.get("session_id") == session_id]
    temporal_res = (
        _evaluate_temporal_shadow(scoped_rows, data_dir, pose_by_id, t_rt, thresholds=thresholds)
        if t_rt is not None else None
    )
    counter_res = (
        _evaluate_counter_shadow(scoped_rows, data_dir, catalog, bout_poses_by_sid, c_rt, session_id=session_id)
        if c_rt is not None else None
    )
    report = {
        "version": 1,
        "mode": mode,
        "backend": "onnx" if use_onnx else "torch",
        "session_filter": session_id or "",
        "temporal": temporal_res,
        "counter": counter_res,
    }
    if out_path is not None:
        _write_json_atomic(out_path, report)
    return report


def _fmt_pct(val: float | None) -> str:
    return "-" if val is None else f"{val:.1%}"


def _fmt_num(val: float | None, digits: int = 2) -> str:
    return "-" if val is None else f"{val:.{digits}f}"


def format_shadow_report(report: dict) -> str:
    lines: list[str] = []
    sess_note = report["session_filter"] or "전체 ready 세션"
    lines.append(
        f"오프라인 Shadow 비교 · mode={report['mode']} · backend={report['backend']} · 대상={sess_note}"
    )

    temp = report.get("temporal")
    if temp is not None:
        lines.append("")
        lines.append(
            f"[1] 시계열 클립 분류 (TCN · {len(temp['classes'])}종"
            f" · 미학습 {temp['unseen_count']}개(새운동일 {temp.get('unseen_day_count', 0)}) / 학습포함 {temp['trained_count']}개"
            f" · 대기제외 {temp['skipped_pending']}개)"
        )
        if not temp.get("provenance_known", True) or not temp.get("day_provenance_known", True):
            lines.append("  참고: 모델에 학습 표본/날짜 이력(trained_sample_ids/trained_sessions)이 없어 새 운동일 검증이 불가능합니다. ready 판정이 보류됩니다.")
            scope_key, scope_label = "all", "이력미확인 전체"
        elif temp["unseen_count"] == 0:
            lines.append("  참고: 미학습 클립이 0개입니다. 아래 수치는 학습 포함(in-sample) 참고값이며, 일반화 성능은 교차 날짜 CV를 기준으로 보세요.")
            scope_key, scope_label = "all", "학습포함 전체"
        elif temp.get("unseen_day_count", 0) > 0:
            scope_key, scope_label = "unseen_day", "새 운동일 미학습"
        else:
            lines.append("  참고: 학습에 없던 날짜의 미학습 클립이 0개입니다(동일일 미학습만 존재). ready 판정에는 새 운동일 평가 또는 교차 날짜 CV가 필요합니다.")
            scope_key, scope_label = "unseen", "동일일 미학습"
        sub = temp[scope_key]
        gem = sub["gemini"]
        loc = sub["local"]
        trap = sub["reject_trap"]
        lines.append(
            f"  Gemini 후보({scope_label}): {gem['total_candidates']}개 중 유지 {gem['gemini_exact_accept']}"
            f" · 종목교정 {gem['human_relabeled']} · 오탐기각 {gem['human_rejected']}"
            f" · 정밀도 {_fmt_pct(gem['gemini_precision'])}"
        )
        lines.append(
            f"  Local TCN({scope_label}): 지원채택 {loc['supported_accepted']}개"
            f" · 정답률 {_fmt_pct(loc['accuracy'])} · Gemini일치 {_fmt_pct(loc['gemini_agreement'])}"
            f" · 교정포착 {loc['relabel_caught']}/{loc['relabel_total']}"
        )
        lines.append(
            f"  기각 오탐 방어({scope_label}): 기각후보 {trap['rejected_total']}개"
            f" · Rest분류 {trap['predicted_rest']}개 · 0.85+ 운동오탐 {trap['high_conf_ex_fp_85']}개"
        )
        lines.append(f"  신뢰도 임계값 캘리브레이션 ({scope_label}):")
        for row in sub["calibration"]:
            lines.append(
                f"    >= {row['threshold']:.2f}: 커버리지 {_fmt_pct(row['coverage'])} ({row['count']})"
                f" · 정답률 {_fmt_pct(row['accuracy'])} · Gemini일치 {_fmt_pct(row['gemini_agree_rate'])}"
                f" · 기각운동오탐 {row['rejected_ex_fp']}"
            )
        cv = temp.get("cross_day_cv") or {}
        if cv.get("valid"):
            lines.append(
                f"  교차 날짜 CV ({cv['folds']}폴드): acc {_fmt_pct(cv['accuracy'])}"
                f" · macro-F1 {_fmt_num(cv['macro_f1'], 3)}"
                f" · 운동 macro-F1 {_fmt_num(cv['exercise_macro_f1'], 3)}"
            )
        elif cv.get("evaluated"):
            lines.append("  교차 날짜 CV: 재평가 필요 (운동 표본 수 미기록 또는 0건 · train-temporal 재학습 필요)")
        if temp.get("per_movement"):
            lines.append("  동작별 준비 상태:")
            for m in temp["per_movement"]:
                eval_d = m.get("eval_days", m["days"])
                eval_s = m.get("eval_samples", m["samples"])
                col_d = m.get("collected_days", eval_d)
                col_s = m.get("collected_samples", eval_s)
                col_note = f"(수집 {col_d}일/{col_s}개)" if (col_d != eval_d or col_s != eval_s) else ""
                reason_note = f" · 보류: {m['readiness_reason']}" if m.get("readiness_reason") else ""
                lines.append(
                    f"    {m['movement']}: [{m['readiness']}] {eval_d}일/{eval_s}개{col_note}"
                    f" · CV F1 {_fmt_num(m['cv_f1'], 3)}"
                    f" · Shadow({m['shadow_scope']}, n={m['shadow_n']}, neg={m.get('neg_n', 0)}) {_fmt_pct(m['shadow_acc'])}"
                    f" · @0.85 cov {_fmt_pct(m['cov_85'])} P {_fmt_pct(m.get('precision_85'))}"
                    f" R {_fmt_pct(m.get('recall_85'))} F1 {_fmt_num(m.get('f1_85'), 3)}"
                    f" FP {m.get('fp_85', 0)}{reason_note}"
                )
    else:
        lines.append("")
        lines.append("[1] 시계열 클립 분류: 호환 모델 없음 (건너뜀)")

    cnt = report.get("counter")
    if cnt is not None:
        lines.append("")
        u = cnt["untrained"]
        a = cnt["all"]
        lines.append(
            f"[2] 연속 구간 카운터 (TCN · {len(cnt['classes'])}종"
            f" · 미학습 {u['bout_count']}구간 / 전체 {a['bout_count']}구간"
            f" · 대기제외 {cnt['skipped_pending_bouts']}구간)"
        )
        if not cnt.get("provenance_known", True):
            lines.append("  참고: 카운터 모델에 학습 구간 이력(trained_bout_ids)이 없어 미학습/학습포함을 구분할 수 없습니다.")
            c_sub, c_label = a, "이력미확인 전체"
        elif u["bout_count"] == 0:
            lines.append("  참고: 미학습 구간이 0개입니다. 아래 합계는 학습 포함(in-sample) 참고값입니다.")
            c_sub, c_label = a, "전체"
        else:
            c_sub, c_label = u, "미학습"
        lines.append(
            f"  {c_label} 비교: Local MAE {_fmt_num(c_sub['local_rep_mae'])}"
            f" (±1회 {_fmt_pct(c_sub['local_within_1_rate'])}, 정확 {_fmt_pct(c_sub['local_exact_rate'])})"
            f" vs Gemini 원시후보 MAE {_fmt_num(c_sub['gemini_raw_rep_mae'])}"
            f" · 합계 Local {c_sub['local_total_reps']} / Gemini {c_sub['gemini_raw_total_reps']}"
            f" / 채택 {c_sub['human_accepted_total_reps']}"
        )
        c_cv = cnt.get("cross_day_cv") or {}
        if c_cv.get("evaluated"):
            fp_total = ((c_cv.get("masked_false_positives") or {}).get("total", 0))
            planned = c_cv.get("planned_folds")
            skipped = c_cv.get("skipped_folds") or 0
            fold_txt = (
                f"{c_cv['folds']}/{planned}폴드, 보류 {skipped}폴드"
                if (planned and skipped > 0)
                else f"{c_cv['folds']}폴드"
            )
            lines.append(
                f"  교차 날짜 CV ({fold_txt}, {c_cv['bout_count']}구간):"
                f" rep MAE {_fmt_num(c_cv['rep_mae'])} · ±1회 {_fmt_pct(c_cv['within_1_rate'])}"
                f" · 타이밍 F1 {_fmt_num(c_cv['timing_f1'], 3)} · 마스킹오탐 {fp_total}회"
            )
        if cnt.get("sessions"):
            lines.append("  세션별 비교:")
            for s in cnt["sessions"]:
                web_txt = "-" if s["web_confirmed_reps"] is None else str(s["web_confirmed_reps"])
                part_txt = f"(부분제외 {s['excluded_partial_confirmed']})" if s["excluded_partial_confirmed"] else ""
                lines.append(
                    f"    {s['day']} {s['session_id']} ({s['bouts']}구간, 미학습 {s['untrained_bouts']}):"
                    f" Local {s['local_reps']} / Gemini {s['gemini_raw_reps']}"
                    f" / 채택 {s['human_accepted_reps']} / 웹확정 {web_txt}{part_txt}"
                )
    else:
        lines.append("")
        lines.append("[2] 연속 구간 카운터: 호환 모델 없음 (건너뜀)")

    return "\n".join(lines)
