"""Pure-stdlib next-session recommender for cross-day movement diversity.

Ranks queued workouts in ``catalog.json`` to unlock a 2nd workout day for
currently single-day movements and cover missing core CrossFit movements.
"""

from __future__ import annotations

import math
import re
from collections import Counter

BENCHMARK_MOVEMENTS: tuple[tuple[str, re.Pattern[str], tuple[str, ...]], ...] = (
    ("Holleyman", re.compile(r"\bholleyman\b", re.IGNORECASE), ("Wallball Shot", "Handstand Push-up", "Power Clean")),
    ("Annie", re.compile(r"\bannie\b", re.IGNORECASE), ("Double-under", "Sit-up")),
    ("Kelly", re.compile(r"\bkelly\b", re.IGNORECASE), ("Box Jump", "Wallball Shot")),
    ("DT", re.compile(r"\bdt\b", re.IGNORECASE), ("Deadlift", "Hang Power Clean", "Push Jerk")),
    ("Jackie", re.compile(r"\bjackie\b", re.IGNORECASE), ("Row", "Thruster", "Pull-up")),
    ("Grace", re.compile(r"\bgrace\b", re.IGNORECASE), ("Clean & Jerk",)),
    ("Diane", re.compile(r"\bdiane\b", re.IGNORECASE), ("Deadlift", "Handstand Push-up")),
    ("Fran", re.compile(r"\bfran\b", re.IGNORECASE), ("Thruster", "Pull-up")),
    ("Murph", re.compile(r"\bmurph\b", re.IGNORECASE), ("Pull-up", "Push-up", "Air Squat")),
    ("Cindy", re.compile(r"\bcindy\b", re.IGNORECASE), ("Pull-up", "Push-up", "Air Squat")),
    ("Helen", re.compile(r"\bhelen\b", re.IGNORECASE), ("KB Swing", "Pull-up")),
    ("Karen", re.compile(r"\bkaren\b", re.IGNORECASE), ("Wallball Shot",)),
    ("Isabel", re.compile(r"\bisabel\b", re.IGNORECASE), ("Power Snatch",)),
    ("Elizabeth", re.compile(r"\belizabeth\b", re.IGNORECASE), ("Clean & Jerk", "Pull-up")),
    ("Nancy", re.compile(r"\bnancy\b", re.IGNORECASE), ("Overhead Squat",)),
    ("JACK", re.compile(r"\bjack\b", re.IGNORECASE), ("Push Press", "KB Swing", "Box Jump")),
    ("Chad", re.compile(r"\bchad\b", re.IGNORECASE), ("DB Box Step-up",)),
    ("Open 18.2", re.compile(r"\b18\.2\b", re.IGNORECASE), ("Burpee", "Power Clean")),
    ("Open 26.2", re.compile(r"\b26\.2\b", re.IGNORECASE), ("Overhead Squat", "Pull-up")),
)

KEYWORD_MOVEMENTS: tuple[tuple[str, re.Pattern[str]], ...] = (
    ("Double-under", re.compile(r"\bdouble[\s-]*unders?\b|\bdu\b", re.IGNORECASE)),
    ("Wallball Shot", re.compile(r"\bwall[\s-]*balls?\b", re.IGNORECASE)),
    ("Handstand Push-up", re.compile(r"\bhandstand[\s-]*push[\s-]*ups?\b|\bhspu\b", re.IGNORECASE)),
    ("Toes to Bar", re.compile(r"\btoes[\s-]*to[\s-]*bar\b|\bt2b\b|\bttb\b", re.IGNORECASE)),
    ("Clean & Jerk", re.compile(r"\bclean\s*(?:&|and)\s*jerks?\b|\bc\s*&\s*j\b", re.IGNORECASE)),
    ("Hang Power Clean", re.compile(r"\bhang[\s-]*(?:power[\s-]*)?cleans?\b", re.IGNORECASE)),
    ("DB Clean", re.compile(r"\b(?:dumbbell|db)[\s-]*cleans?\b", re.IGNORECASE)),
    ("Power Clean", re.compile(r"\bpower[\s-]*cleans?\b|\bcleans?\b", re.IGNORECASE)),
    ("Hang Power Snatch", re.compile(r"\bhang[\s-]*(?:power[\s-]*)?snatch(?:es)?\b", re.IGNORECASE)),
    ("Power Snatch", re.compile(r"\bpower[\s-]*snatch(?:es)?\b|\bsnatch(?:es)?\b", re.IGNORECASE)),
    ("Deadlift", re.compile(r"\b(?:sumo[\s-]*)?deadlifts?\b", re.IGNORECASE)),
    ("Overhead Squat", re.compile(r"\boverhead[\s-]*squats?\b|\bohs\b", re.IGNORECASE)),
    ("Front Squat", re.compile(r"\bfront[\s-]*squats?\b", re.IGNORECASE)),
    ("Back Squat", re.compile(r"\bback[\s-]*squats?\b", re.IGNORECASE)),
    ("Air Squat", re.compile(r"\bair[\s-]*squats?\b|\bsquats?\b", re.IGNORECASE)),
    ("DB Box Step-up", re.compile(r"\b(?:dumbbell|db)?[\s-]*box[\s-]*step[\s-]*ups?\b", re.IGNORECASE)),
    ("Box Jump", re.compile(r"\bbox[\s-]*jumps?\b", re.IGNORECASE)),
    ("Pull-up", re.compile(r"\b(?:strict[\s-]*)?pull[\s-]*ups?\b|\bchest[\s-]*to[\s-]*bar\b|\bc2b\b", re.IGNORECASE)),
    ("Push-up", re.compile(r"\bpush[\s-]*ups?\b", re.IGNORECASE)),
    ("Push Jerk", re.compile(r"\bpush[\s-]*jerks?\b", re.IGNORECASE)),
    ("Push Press", re.compile(r"\bpush[\s-]*press(?:es)?\b", re.IGNORECASE)),
    ("Thruster", re.compile(r"\bthrusters?\b", re.IGNORECASE)),
    ("Devil Press", re.compile(r"\bdevil[\s-]*press(?:es)?\b", re.IGNORECASE)),
    ("Burpee", re.compile(r"\b(?:reverse[\s-]*|bar[\s-]*facing[\s-]*)?burpees?\b", re.IGNORECASE)),
    ("DB Lunge", re.compile(r"\b(?:dumbbell|db)?[\s-]*lunges?\b", re.IGNORECASE)),
    ("Sit-up", re.compile(r"\bsit[\s-]*ups?\b", re.IGNORECASE)),
    ("KB Swing", re.compile(r"\b(?:kettlebell|kb)[\s-]*swings?\b", re.IGNORECASE)),
    ("Row", re.compile(r"\brow(?:ing|er)?\b", re.IGNORECASE)),
)

CORE_MISSING_MOVEMENTS = frozenset({
    "Pull-up",
    "Thruster",
    "Burpee",
    "Box Jump",
    "Row",
    "Push-up",
    "Sit-up",
    "KB Swing",
    "Push Press",
    "Push Jerk",
    "Hang Power Clean",
    "Muscle-up",
})


def _is_rest(label: str) -> bool:
    return str(label or "").strip().casefold() in ("rest", "휴식")


def infer_title_movements(title: str) -> tuple[list[str], list[str]]:
    """Infer likely movements and matched benchmark tags from a workout title."""
    text = str(title or "").strip()
    if not text:
        return [], []
    movements: list[str] = []
    tags: list[str] = []
    seen_mov: set[str] = set()
    for tag, pattern, implied in BENCHMARK_MOVEMENTS:
        if pattern.search(text):
            tags.append(tag)
            for mov in implied:
                if mov not in seen_mov:
                    seen_mov.add(mov)
                    movements.append(mov)
    for mov, pattern in KEYWORD_MOVEMENTS:
        if pattern.search(text):
            # Avoid double-counting generic "Clean" / "Snatch" when a more specific variant matched.
            if mov == "Power Clean" and (
                "Clean & Jerk" in seen_mov or "Hang Power Clean" in seen_mov or "DB Clean" in seen_mov
            ):
                continue
            if mov == "Power Snatch" and "Hang Power Snatch" in seen_mov:
                continue
            if mov == "Air Squat" and (
                "Overhead Squat" in seen_mov or "Front Squat" in seen_mov or "Back Squat" in seen_mov
            ):
                continue
            if mov == "Push-up" and "Handstand Push-up" in seen_mov:
                continue
            if mov not in seen_mov:
                seen_mov.add(mov)
                movements.append(mov)
    return movements, tags


def _score_candidate(
    movements: list[str],
    cand_day: str,
    sim_days: dict[str, set[str]],
    sim_reps: dict[str, int],
) -> tuple[int, list[str]]:
    score = 0
    unlock_2nd: list[str] = []
    same_day_boost: list[str] = []
    new_core: list[str] = []
    new_other: list[str] = []
    low_boost: list[str] = []
    for mov in movements:
        existing_days = sim_days.get(mov, set())
        d_cnt = len(existing_days)
        r_cnt = int(sim_reps.get(mov, 0))
        is_new_day = bool(cand_day) and cand_day not in existing_days
        if d_cnt == 1 and is_new_day:
            score += 100 + min(60, int(round(10.0 * math.log2(1 + r_cnt))))
            unlock_2nd.append(mov)
        elif d_cnt == 1:
            score += 10 if r_cnt < 20 else 5
            same_day_boost.append(mov)
        elif d_cnt == 0 and mov in CORE_MISSING_MOVEMENTS:
            score += 45
            new_core.append(mov)
        elif d_cnt == 0:
            score += 25
            new_other.append(mov)
        elif d_cnt >= 2 and r_cnt < 20:
            score += 25
            low_boost.append(mov)
        else:
            score += 5
    reasons: list[str] = []
    if unlock_2nd:
        reasons.append(", ".join(unlock_2nd) + " 2일차 확보")
    if new_core:
        reasons.append(", ".join(new_core) + " 신규 핵심 동작")
    if new_other:
        reasons.append(", ".join(new_other) + " 신규 동작")
    if low_boost:
        reasons.append(", ".join(low_boost) + " 소수 보강")
    if same_day_boost:
        reasons.append(", ".join(same_day_boost) + " 같은 날 표본 보강")
    if not reasons and movements:
        reasons.append(", ".join(movements) + " 추가 일차 보강")
    return score, reasons


def recommend_sessions(catalog: dict, rows: list[dict], *, limit: int = 10) -> dict:
    """Greedily rank queued sessions by marginal movement-day and coverage gain."""
    days_by_mov: dict[str, set[str]] = {}
    reps_by_mov: Counter[str] = Counter()
    for row in rows:
        if row.get("decision") != "accept":
            continue
        mov = str(row.get("movement") or "").strip()
        if not mov or _is_rest(mov):
            continue
        reps_by_mov[mov] += 1
        days_by_mov.setdefault(mov, set()).add(str(row.get("day") or ""))

    single_day = [
        {"movement": m, "reps": int(reps_by_mov[m]), "day": sorted(ds)[0]}
        for m, ds in sorted(days_by_mov.items(), key=lambda kv: (-reps_by_mov[kv[0]], kv[0]))
        if len(ds) == 1
    ]
    multi_day = [
        {"movement": m, "reps": int(reps_by_mov[m]), "days": len(ds)}
        for m, ds in sorted(days_by_mov.items(), key=lambda kv: (-len(kv[1]), -reps_by_mov[kv[0]], kv[0]))
        if len(ds) >= 2
    ]
    low_sample = [x for x in multi_day if x["reps"] < 20]

    queued = [item for item in catalog.values() if item.get("status") == "queued"]
    annotated = []
    for item in queued:
        sid = str(item.get("session_id") or "")
        title = str(item.get("title") or "")
        movs, tags = infer_title_movements(title)
        annotated.append({
            "item": item,
            "sid": sid,
            "day": str(item.get("day") or ""),
            "title": title,
            "sort": float(item.get("sort") or 0.0),
            "movements": movs,
            "tags": tags,
        })

    sim_days: dict[str, set[str]] = {m: set(ds) for m, ds in days_by_mov.items()}
    sim_reps: dict[str, int] = dict(reps_by_mov)
    remaining = list(annotated)
    recommendations: list[dict] = []

    max_picks = max(0, int(limit))
    while len(recommendations) < max_picks and remaining:
        best_idx = -1
        best_key = None
        best_score = 0
        best_reasons: list[str] = []
        for idx, cand in enumerate(remaining):
            if not cand["movements"]:
                continue
            sc, reasons = _score_candidate(cand["movements"], cand["day"], sim_days, sim_reps)
            if sc <= 0:
                continue
            key = (-sc, -cand["sort"], cand["sid"])
            if best_key is None or key < best_key:
                best_key = key
                best_idx = idx
                best_score = sc
                best_reasons = reasons
        if best_idx < 0:
            break
        picked = remaining.pop(best_idx)
        for mov in picked["movements"]:
            sim_days.setdefault(mov, set()).add(picked["day"])
        tag_prefix = ("[" + ", ".join(picked["tags"]) + "] ") if picked["tags"] else ""
        recommendations.append({
            "session_id": picked["sid"],
            "day": picked["day"],
            "title": picked["title"],
            "score": best_score,
            "tags": picked["tags"],
            "movements": picked["movements"],
            "reason": tag_prefix + " · ".join(best_reasons),
        })

    if len(recommendations) < max_picks and remaining:
        fallback = [c for c in remaining if not c["sid"].startswith("WARMUP-")]
        fallback.sort(key=lambda c: (-c["sort"], c["sid"]))
        for picked in fallback[: max_picks - len(recommendations)]:
            recommendations.append({
                "session_id": picked["sid"],
                "day": picked["day"],
                "title": picked["title"],
                "score": 0,
                "tags": [],
                "movements": [],
                "reason": "제목 미상 · 최근 WOD 순",
            })

    return {
        "queued_total": len(queued),
        "single_day": single_day,
        "multi_day": multi_day,
        "low_sample": low_sample,
        "recommendations": recommendations,
    }


def format_recommendations(result: dict, *, profile: int = 1, cmd_count: int = 5) -> str:
    lines: list[str] = []
    single_day = result.get("single_day") or []
    multi_day = result.get("multi_day") or []
    low_sample = result.get("low_sample") or []
    recs = result.get("recommendations") or []

    lines.append(
        f"다음 수집 추천 · 미수집 {result.get('queued_total', 0)}건"
        f" · 다중일 동작 {len(multi_day)}종 · 단일일 동작 {len(single_day)}종"
    )
    if single_day:
        sd_txt = ", ".join(f"{x['movement']}({x['reps']})" for x in single_day)
        lines.append(f"  1일차만 보유(교차검증 제외 중): {sd_txt}")
    if low_sample:
        ls_txt = ", ".join(f"{x['movement']}({x['days']}일/{x['reps']})" for x in low_sample)
        lines.append(f"  다중일 소수(20개 미만): {ls_txt}")

    if not recs:
        lines.append("추천할 미수집 세션이 없습니다.")
        return "\n".join(lines)

    lines.append("")
    lines.append(f"추천 세션 상위 {len(recs)}건 (그리디 한계 이득 순):")
    for idx, rec in enumerate(recs, 1):
        lines.append(f"  {idx}. {rec['day']} {rec['session_id']} · {rec['title']}")
        lines.append(f"     이유: {rec['reason']}")

    top = recs[: min(max(1, cmd_count), len(recs))]
    prof_flag = f" --profile {profile}" if profile != 1 else ""
    sess_args = " ".join(f"--session {r['session_id']}" for r in top)
    lines.append("")
    lines.append(f"실행 명령 (상위 {len(top)}건):")
    lines.append(f"  python3 train/run.py{prof_flag} sync {sess_args}")
    lines.append(f"  train/.venv/bin/python train/run.py{prof_flag} pose {sess_args} --include-bouts --fast --qa-per-session 0")
    return "\n".join(lines)
