"""Local, closed-set classification of already segmented movement samples."""

import hashlib
import json
import math
import operator
import statistics
from collections import Counter
from datetime import date
from pathlib import Path
from tempfile import NamedTemporaryFile


FEATURES = {
    "video": [f"video_{i}" for i in range(8)],
    "sensor": ["acc_x", "acc_y", "acc_z", "sd_x", "sd_y", "sd_z", "sd_norm"],
}


def _values(row, columns):
    try:
        values = [float(row.get(k)) for k in columns]
    except (TypeError, ValueError):
        return None
    return values if all(map(math.isfinite, values)) else None


def _normalize(values, model):
    return [(v - m) / s for v, m, s in zip(values, model["mean"], model["scale"])]


def _fit(examples, columns):
    """One binary classifier per movement. The two sides each get half the weight."""
    features = list(zip(*(x for _, _, x in examples)))
    counts = Counter(label for _, label, _ in examples)
    model = {
        "columns": columns, "counts": dict(counts),
        "mean": [statistics.mean(col) for col in features],
        "scale": [statistics.pstdev(col) or 1.0 for col in features],
        "classifiers": {},
    }
    x = [_normalize(v, model) for _, _, v in examples]
    transposed = list(zip(*x))
    for label in sorted(counts):
        y = [int(name == label) for _, name, _ in examples]
        weights = [0.0] * len(columns)
        bias = 0.0
        positives = counts[label]
        factors = [0.5 / (positives if target else len(y) - positives) for target in y]
        for _ in range(100):
            errors = []
            for sample, target, factor in zip(x, y, factors):
                z = bias + sum(map(operator.mul, weights, sample))
                prob = 1 / (1 + math.exp(-max(-60, min(60, z))))
                errors.append(factor * (prob - target))
            bias -= 0.15 * sum(errors)
            weights = [w - 0.15 * (sum(map(operator.mul, errors, col)) + 0.02 * w)
                       for w, col in zip(weights, transposed)]
        model["classifiers"][label] = {"weights": weights, "bias": bias}
    return model


def _predict(values, model):
    x = _normalize(values, model)
    scores = {name: c["bias"] + sum(map(operator.mul, x, c["weights"]))
              for name, c in model["classifiers"].items()}
    return max(scores, key=scores.get)


def predict(row, artifact):
    """Use only the saved preprocessing for each available input."""
    result = {}
    for kind, model in artifact["models"].items():
        values = _values(row, model["columns"])
        if values is not None:
            result[kind] = _predict(values, model)
    return result


def _evaluate(examples, columns, day):
    """Hold out the entire latest date, even if it lacks usable data for one sensor."""
    earlier = [e for e in examples if e[0] < day]
    latest = [e for e in examples if e[0] == day]
    seen = Counter(label for _, label, _ in earlier)
    targets = Counter(label for _, label, _ in latest)
    report = {
        "day": day, "train_count": len(earlier), "test_count": len(latest),
        "unsupported": {k: n for k, n in targets.items() if k not in seen},
        "evaluated": False,
    }
    if len(seen.keys() & targets.keys()) < 2:
        report["reason"] = "이전 날짜와 최신 날짜에 공통으로 등장한 동작이 2종 미만입니다."
        return report
    held_out_model = _fit(earlier, columns)
    known = [(label, x) for _, label, x in latest if label in seen]
    correct = sum(_predict(x, held_out_model) == label for label, x in known)
    baseline = seen.most_common(1)[0][0]
    report.update(evaluated=True, scored=len(known), correct=correct,
                  accuracy=correct / len(known), majority_accuracy=targets[baseline] / len(known))
    return report


FEATURE_VERSION = 1


def label_fingerprint(pairs, *, feature_version=FEATURE_VERSION):
    """Deterministic SHA-256 fingerprint over (sample_id, movement) pairs and feature version."""
    items = sorted((str(rid), str(mov or "").strip()) for rid, mov in pairs)
    payload = {"feature_version": int(feature_version), "pairs": items}
    raw = json.dumps(payload, sort_keys=True, ensure_ascii=False, separators=(",", ":")).encode("utf-8")
    return hashlib.sha256(raw).hexdigest()


def is_trainable_movement(movement):
    return str(movement or "").strip().casefold() not in ("", "rest", "휴식")


def sample_trained_state(sample_id, artifact):
    if not artifact or "trained_sample_ids" not in artifact:
        return "unknown"
    return "trained" if sample_id in set(artifact["trained_sample_ids"]) else "untrained"


def trainable_model_sample_ids(rows):
    """Return {model_kind: sorted sample IDs} that actually train each sub-model (>= 2 classes)."""
    accepted = [
        r for r in rows
        if r.get("decision") == "accept" and is_trainable_movement(r.get("movement"))
    ]
    out = {}
    for kind, columns in FEATURES.items():
        usable = [r for r in accepted if _values(r, columns) is not None]
        if len({str(r["movement"]).strip() for r in usable}) >= 2:
            out[kind] = sorted({str(r["id"]) for r in usable})
    return out


def expected_session_models(session_id, rows, model_sample_ids=None):
    """Return sorted sub-model kinds expected to cover accepted samples in one session."""
    if model_sample_ids is None:
        model_sample_ids = trainable_model_sample_ids(rows)
    accepted_ids = {
        str(r["id"]) for r in rows
        if r.get("session_id") == session_id
        and r.get("decision") == "accept"
        and is_trainable_movement(r.get("movement"))
    }
    return sorted(
        kind for kind, mids in model_sample_ids.items()
        if accepted_ids & set(mids)
    )


def model_status(rows, artifact):
    """Classify baseline reviewed.json provenance and freshness against current accepted rows."""
    accepted_rows = [
        r for r in rows
        if r.get("decision") == "accept" and is_trainable_movement(r.get("movement"))
    ]
    current_accepted = sorted({str(r["id"]) for r in accepted_rows})
    if not artifact:
        return "missing", "미학습 (reviewed.json 없음)"
    required = ("trained_sample_ids", "feature_version", "label_fingerprint", "model_sample_ids")
    if any(k not in artifact for k in required):
        return "unknown_provenance", "기존 모델의 학습 이력·입력 버전 미확인"
    if artifact["feature_version"] != FEATURE_VERSION:
        return "stale_version", "특징 버전 변경"
    trained_ids = sorted(artifact.get("trained_sample_ids") or ())
    if trained_ids != current_accepted:
        trained_set = set(trained_ids)
        accepted_set = set(current_accepted)
        new_cnt = len(accepted_set - trained_set)
        removed_cnt = len(trained_set - accepted_set)
        return "stale_ids", f"미반영 채택 +{new_cnt} / 제외 -{removed_cnt}"
    cur_label_fp = label_fingerprint(((r["id"], r.get("movement")) for r in accepted_rows))
    if artifact["label_fingerprint"] != cur_label_fp:
        return "stale_labels", "라벨 교정 변경"
    saved_inputs = {
        k: sorted(v or ())
        for k, v in (artifact.get("model_sample_ids") or {}).items()
    }
    cur_inputs = trainable_model_sample_ids(accepted_rows)
    if saved_inputs != cur_inputs:
        return "stale_inputs", "모델 입력·센서 변경"
    return "latest", f"{len(artifact.get('trained_sessions') or {})}세션 · {len(current_accepted)}샘플 반영"


def session_train_status(item, rows, artifact, *, expected_models=None):
    if item["status"] == "skipped":
        return "skipped", "반복없음"
    if item["status"] != "ready":
        return "unsynced", "미수집"
    pending = sum(1 for r in rows if r["decision"] == "pending")
    accepted_rows = [r for r in rows if r["decision"] == "accept" and is_trainable_movement(r["movement"])]
    accepted = sorted(r["id"] for r in accepted_rows)
    if not accepted:
        if pending > 0:
            return "needs_review", f"검수대기(대기 {pending})"
        return "no_accepted", "채택없음"
    if not artifact:
        return "untrained", "미학습(재학습필요)"
    if not isinstance(artifact.get("trained_sessions"), dict):
        return "needs_retrain", "재학습필요(이력미기록)"
    if "feature_version" not in artifact or "label_fingerprint" not in artifact:
        return "needs_retrain", "재학습필요(이력미확인)"
    if artifact["feature_version"] != FEATURE_VERSION:
        return "stale", "판정변경(재학습필요)"
    rec = artifact["trained_sessions"].get(item["session_id"])
    trained_ids = sorted(rec.get("sample_ids") or ()) if isinstance(rec, dict) else []
    if trained_ids == accepted:
        if not isinstance(rec, dict) or not rec.get("label_fingerprint"):
            return "needs_retrain", "재학습필요(이력미확인)"
        cur_fp = label_fingerprint(((r["id"], r["movement"]) for r in accepted_rows), feature_version=FEATURE_VERSION)
        if rec["label_fingerprint"] != cur_fp:
            return "stale", "판정변경(재학습필요)"
        if expected_models is not None and sorted(rec.get("models") or ()) != sorted(expected_models):
            return "stale", "입력변경(재학습필요)"
        if pending > 0:
            return "partial_trained", f"일부학습(대기 {pending})"
        return "trained", "학습완료"
    if not trained_ids:
        return "untrained", "미학습(재학습필요)"
    return "stale", "판정변경(재학습필요)"


def train(rows, output_dir, preview=False):
    """Evaluate on a chronological split, then fit final models to every usable row."""
    allowed = {"accept", "pending"} if preview else {"accept"}
    selected = [r for r in rows if r["decision"] in allowed and is_trainable_movement(r["movement"])]
    selected.sort(key=lambda r: (r["day"], r["session_id"], r["id"]))
    sessions = {}
    ids = set()
    for row in selected:
        sid, day = row["session_id"], row["day"]
        if not sid or date.fromisoformat(day).isoformat() != day or sessions.setdefault(sid, day) != day:
            raise ValueError("세션별로 하나의 운동 날짜(YYYY-MM-DD)가 필요합니다.")
        key = (sid, row["id"])
        if key in ids:
            raise ValueError("한 세션에 중복된 샘플 ID가 있습니다.")
        ids.add(key)

    mode = "preview" if preview else "reviewed"
    models, reports, model_used = {}, {}, {}
    summary = {"path": None, "selected": len(selected), "evaluation": reports}
    print("예비 학습 · 미검수 포함" if preview else "검수 학습 · 채택만 사용", len(selected), "개")
    for kind, columns in FEATURES.items():
        entries = [
            (r["day"], r["movement"].strip(), x, r["session_id"], r["id"])
            for r in selected
            if (x := _values(r, columns)) is not None
        ]
        data = [(d, m, x) for d, m, x, _, _ in entries]
        missing = len(selected) - len(data)
        title = "영상" if kind == "video" else "가속도"
        if len({label for _, label, _ in data}) < 2:
            reports[kind] = {"missing": missing, "evaluated": False, "reason": "학습 가능한 동작 2종 미만"}
            print(f"{title} 학습 보류 · 유효 동작 2종 미만 · 결측 {missing}개")
            continue
        report = reports[kind] = _evaluate(data, columns, selected[-1]["day"])
        report["missing"] = missing
        if report["evaluated"]:
            outcome = (f"{report['day']} 기존 동작 일치 {report['correct']}/{report['scored']}"
                       f" · 다수 동작 기준 {report['majority_accuracy']:.1%}")
        else:
            outcome = f"날짜 간 평가 보류 · {report['reason']}"
        print(f"{title} {len(data)}개 · 결측 {missing}개 · {outcome}")
        if report["unsupported"]:
            print("과거 학습에 없던 최신 동작", report["unsupported"])
        models[kind] = _fit(data, columns)
        model_used[kind] = {(sid, rid) for _, _, _, sid, rid in entries}
    if not models:
        print("저장할 수 있는 모델이 없습니다. 기존 파일은 유지합니다.")
        return summary

    by_session = {}
    by_session_pairs = {}
    all_pairs = []
    model_sessions = {k: set() for k in models}
    row_mov = {(r["session_id"], r["id"]): r["movement"].strip() for r in selected}
    for kind, pairs in model_used.items():
        for sid, rid in pairs:
            by_session.setdefault(sid, set()).add(rid)
            model_sessions[kind].add(sid)
    for sid, sids in by_session.items():
        s_pairs = [(rid, row_mov[(sid, rid)]) for rid in sids]
        by_session_pairs[sid] = s_pairs
        all_pairs.extend(s_pairs)
    trained_sample_ids = sorted({rid for sids in by_session.values() for rid in sids})
    overall_fp = label_fingerprint(all_pairs, feature_version=FEATURE_VERSION)
    model_sample_ids = {k: sorted({rid for _, rid in pairs}) for k, pairs in sorted(model_used.items())}
    trained_sessions = {
        sid: {
            "day": sessions[sid],
            "count": len(sids),
            "sample_ids": sorted(sids),
            "label_fingerprint": label_fingerprint(by_session_pairs[sid], feature_version=FEATURE_VERSION),
            "models": sorted(k for k in models if sid in model_sessions[k]),
        }
        for sid, sids in sorted(by_session.items())
    }

    folder = Path(output_dir)
    folder.mkdir(parents=True, exist_ok=True, mode=0o700)
    target = folder / f"{mode}.json"
    artifact = {
        "version": 1,
        "feature_version": FEATURE_VERSION,
        "label_fingerprint": overall_fp,
        "model_sample_ids": model_sample_ids,
        "mode": mode, "algorithm": "logistic_ovr",
        "eval_holdout_day": selected[-1]["day"],
        "trained_sample_ids": trained_sample_ids,
        "trained_sessions": trained_sessions,
        "evaluation": reports, "models": models,
    }
    f = NamedTemporaryFile(dir=folder, mode="w", encoding="utf-8", delete=False)
    temp = Path(f.name)
    try:
        with f:
            json.dump(artifact, f, ensure_ascii=False, allow_nan=False, indent=2)
        temp.replace(target)
    finally:
        temp.unlink(missing_ok=True)
    summary["path"] = str(target)
    print("전체 유효 샘플로 재학습 후 저장", target)
    return summary
