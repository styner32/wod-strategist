"""Extract muted, per-repetition videos and optional chest accelerometer features."""

import bisect
import json
import math
import statistics
import subprocess
from pathlib import Path


ACC = ("acc_x", "acc_y", "acc_z", "sd_x", "sd_y", "sd_z", "sd_norm")
CLOCK_FIELDS = ("start_secs", "end_secs", "media_start_secs", "media_end_secs")
CLIP_PAD_SECS = 1.5
BOUT_PAD_SECS = 2.0
BOUT_MAX_SECS = 180.0
BOUT_OVERLAP_SECS = 5.0
REST_CLIP_SECS = 4.0
REST_MIN_SPAN_SECS = 2.5
REST_EXERCISE_MARGIN_SECS = 1.0
MAX_REST_SAMPLES = 15
TRACKING_MIN_CONFIDENCE = 0.7
CLIP_FPS = 30
CLIP_VF = (
    "scale=if(gt(min(iw\\,ih)\\,720)\\,if(gte(iw\\,ih)\\,-2\\,720)\\,trunc(iw/2)*2):"
    "if(gt(min(iw\\,ih)\\,720)\\,if(gte(iw\\,ih)\\,720\\,-2)\\,trunc(ih/2)*2),fps=30"
)


def _norm_movement(value):
    return " ".join(str(value or "").lower().replace("-", " ").replace("_", " ").split())


def _number(value):
    return type(value) in (int, float) and math.isfinite(value)


def _valid(start, end):
    return _number(start) and _number(end) and 0 <= start < end


def events(progress):
    """Only absolute merged-video times. No estimates from totals or chunk clocks."""
    if not isinstance(progress, dict) or progress.get("clock") != "media":
        return []
    reps = []
    for interval in progress.get("intervals") or []:
        if not isinstance(interval, dict) or interval.get("activity", "exercise") != "exercise":
            continue
        for e in interval.get("rep_events") or []:
            if not isinstance(e, dict) or e.get("unit") != "reps" or e.get("complete") is not True:
                continue
            start, end, label = e.get("start_secs"), e.get("end_secs"), e.get("movement")
            if _valid(start, end) and isinstance(label, str) and label.strip():
                reps.append((float(start), float(end), label.strip()))

    result, last_end = [], {}
    for start, end, label in sorted(reps, key=lambda row: row[:2]):
        # Identical or overlapping observations of one movement must not count twice.
        if start >= last_end.get(label.casefold(), 0) - 1e-6:
            result.append((start, end, label))
            last_end[label.casefold()] = end
    return result


def tracking_anchors(chunks):
    """Extract verified media-clock target tracking boxes from completed chunks."""
    anchors, seen = [], set()
    for chunk in chunks or ():
        if not isinstance(chunk, dict) or chunk.get("status") != "COMPLETED":
            continue
        a_start, b_end = chunk.get("media_start_secs"), chunk.get("media_end_secs")
        if not _valid(a_start, b_end):
            continue
        raw_tc = chunk.get("target_cues")
        if isinstance(raw_tc, str):
            try:
                tp = json.loads(raw_tc)
            except (ValueError, TypeError):
                continue
        elif isinstance(raw_tc, dict):
            tp = raw_tc
        else:
            continue
        if not isinstance(tp, dict) or tp.get("ambiguous") is True:
            continue
        chunk_conf, tp_conf = chunk.get("target_confidence"), tp.get("confidence")
        valid_confs = [float(c) for c in (chunk_conf, tp_conf) if _number(c) and 0 <= c <= 1]
        if any(0 < c < TRACKING_MIN_CONFIDENCE for c in valid_confs):
            continue
        eff_conf = max(valid_confs, default=0.0)
        if eff_conf < TRACKING_MIN_CONFIDENCE:
            continue
        region = str(tp.get("frame_region") or "").strip()
        station = str(tp.get("station") or "").strip()
        span = float(b_end) - float(a_start)
        for item in tp.get("boxes") or ():
            if not isinstance(item, dict):
                continue
            t = item.get("t")
            box = item.get("box_2d")
            if not _number(t) or not (0 <= float(t) <= span + 0.05):
                continue
            if not isinstance(box, list) or len(box) != 4 or not all(_number(v) and 0 <= float(v) <= 1000 for v in box):
                continue
            ymin, xmin, ymax, xmax = (float(v) for v in box)
            if ymin >= ymax or xmin >= xmax:
                continue
            media_t = round(min(float(b_end), float(a_start) + float(t)), 4)
            box_rounded = [round(ymin, 2), round(xmin, 2), round(ymax, 2), round(xmax, 2)]
            key = (media_t, tuple(box_rounded))
            if key in seen:
                continue
            seen.add(key)
            anchors.append({
                "t": media_t,
                "box_2d": box_rounded,
                "confidence": round(eff_conf, 4),
                "frame_region": region,
                "station": station,
                "chunk_start": round(float(a_start), 4),
                "chunk_end": round(float(b_end), 4),
            })
    anchors.sort(key=lambda a: (a["t"], a["box_2d"]))
    return anchors


def count_anchors(anchors, start, end, margin=5.0):
    return sum(1 for a in anchors or () if start - margin <= a["t"] <= end + margin)


def pause_boundaries(chunks):
    """Identify merged-media cut points corresponding to recording pauses."""
    try:
        segments = clock_segments(chunks)
    except ValueError:
        return []
    cuts = []
    for (_, b1, _, d1), (a2, _, c2, _) in zip(segments, segments[1:]):
        if (a2 - b1) - (c2 - d1) > 1.0:
            cuts.append(round(float(d1), 4))
            if abs(c2 - d1) > 1e-3:
                cuts.append(round(float(c2), 4))
    return sorted(set(cuts))


def _padded_bounds(start, end, pad, length, cuts=()):
    lo = max(0.0, float(start) - pad)
    hi = min(float(length), float(end) + pad)
    for cut in cuts or ():
        if lo < cut <= start + 1e-6:
            lo = max(lo, cut)
        if end - 1e-6 <= cut < hi:
            hi = min(hi, cut)
    lo = min(lo, float(start))
    hi = max(hi, float(end))
    return round(lo, 4), round(hi, 4)


def _subtract_intervals(span, forbidden):
    parts = [span]
    for fs, fe in forbidden:
        nxt = []
        for s, e in parts:
            if fe <= s or fs >= e:
                nxt.append((s, e))
                continue
            if fs > s:
                nxt.append((s, fs))
            if fe < e:
                nxt.append((fe, e))
        parts = nxt
        if not parts:
            break
    return parts


def rest_events(progress, confirmations=(), reps=(), max_samples=None):
    """Sample verified rest/non-exercise spans strictly excluding unanalyzed gaps."""
    raw = []
    confirmed_non_rest = []
    for rec in confirmations or ():
        if not isinstance(rec, dict) or rec.get("status") != "confirmed":
            continue
        rs, re_ = rec.get("start_secs"), rec.get("end_secs")
        if not _valid(rs, re_):
            continue
        outcome = (rec.get("outcome") or "completed").strip().lower()
        if outcome == "rest":
            raw.append((float(rs), float(re_), "confirmed_rest", 0))
        else:
            confirmed_non_rest.append((float(rs) - REST_EXERCISE_MARGIN_SECS, float(re_) + REST_EXERCISE_MARGIN_SECS))

    ai_forbidden = list(confirmed_non_rest)
    for rs, re_, _ in reps or ():
        if _valid(rs, re_):
            ai_forbidden.append((float(rs) - REST_EXERCISE_MARGIN_SECS, float(re_) + REST_EXERCISE_MARGIN_SECS))

    if isinstance(progress, dict) and progress.get("clock") == "media":
        for interval in progress.get("intervals") or ():
            if not isinstance(interval, dict):
                continue
            s, e = interval.get("start_secs"), interval.get("end_secs")
            if not _valid(s, e):
                continue
            if interval.get("activity", "exercise") == "rest":
                raw.append((float(s), float(e), "observed_rest", 1))
            else:
                ai_forbidden.append((float(s) - REST_EXERCISE_MARGIN_SECS, float(e) + REST_EXERCISE_MARGIN_SECS))
        for gap in progress.get("unassessed") or ():
            if not isinstance(gap, dict) or gap.get("clock") != "media":
                continue
            s, e = gap.get("start_secs"), gap.get("end_secs")
            if not _valid(s, e):
                continue
            if gap.get("reason") == "skipped_non_exercise":
                raw.append((float(s), float(e), "skipped_non_exercise", 2))
            else:
                ai_forbidden.append((float(s), float(e)))

    candidates = []
    for s, e, source, priority in raw:
        forbidden = confirmed_non_rest if priority == 0 else ai_forbidden
        for cs, ce in _subtract_intervals((s, e), forbidden):
            dur = ce - cs
            if dur < REST_MIN_SPAN_SECS:
                continue
            if dur <= REST_CLIP_SECS:
                candidates.append((cs, ce, source, priority))
            else:
                pos = cs
                while pos + REST_CLIP_SECS <= ce + 1e-6:
                    candidates.append((pos, min(ce, pos + REST_CLIP_SECS), source, priority))
                    pos += REST_CLIP_SECS * 2

    candidates.sort(key=lambda c: (c[3], c[0], c[1]))
    chosen = []
    for cand in candidates:
        s, e = cand[0], cand[1]
        if any(s < ke - 1e-6 and e > ks + 1e-6 for ks, ke, _, _ in chosen):
            continue
        chosen.append(cand)

    cap = max_samples if max_samples is not None else min(MAX_REST_SAMPLES, max(4, len(reps or ()) // 3))
    if len(chosen) > cap:
        p0 = sorted([c for c in chosen if c[3] == 0], key=lambda c: (c[0], c[1]))
        others = sorted([c for c in chosen if c[3] != 0], key=lambda c: (c[0], c[1]))
        if len(p0) >= cap:
            chosen = p0[:cap]
        else:
            need = cap - len(p0)
            if need == 1:
                picked = [others[len(others) // 2]]
            else:
                picked = [others[round(i * (len(others) - 1) / (need - 1))] for i in range(need)]
            chosen = p0 + picked

    chosen.sort(key=lambda c: (c[0], c[1]))
    return [(round(s, 4), round(e, 4), "Rest", source) for s, e, source, _ in chosen]


def bout_spans(progress, reps, confirmations=(), cuts=()):
    """Build contiguous exercise bouts on the media clock for temporal models."""
    valid_reps = sorted(((float(s), float(e), str(m)) for s, e, m in (reps or ()) if _valid(s, e)), key=lambda r: r[:2])
    raw = []
    if isinstance(progress, dict) and progress.get("clock") == "media":
        for interval in progress.get("intervals") or ():
            if not isinstance(interval, dict) or interval.get("activity", "exercise") != "exercise":
                continue
            s, e = interval.get("start_secs"), interval.get("end_secs")
            if _valid(s, e):
                raw.append((float(s), float(e)))
    if not raw and valid_reps:
        cur_s, cur_e = valid_reps[0][0], valid_reps[0][1]
        for rs, re_, _ in valid_reps[1:]:
            crossed = any(cur_e - 1e-6 <= cut <= rs + 1e-6 for cut in cuts or ())
            if rs - cur_e <= 10.0 and not crossed:
                cur_e = max(cur_e, re_)
            else:
                raw.append((cur_s, cur_e))
                cur_s, cur_e = rs, re_
        raw.append((cur_s, cur_e))

    raw.sort()
    merged = []
    for s, e in raw:
        if not merged:
            merged.append([s, e])
            continue
        ps, pe = merged[-1]
        crossed = any(pe - 1e-6 <= cut <= s + 1e-6 for cut in cuts or ())
        if s - pe <= 0.5 and not crossed:
            merged[-1][1] = max(pe, e)
        else:
            merged.append([s, e])

    valid_confs = [
        rec for rec in (confirmations or ())
        if isinstance(rec, dict) and rec.get("status") == "confirmed" and _valid(rec.get("start_secs"), rec.get("end_secs"))
    ]
    bouts = []
    for b_start, b_end in merged:
        if not any(rs < b_end and re_ > b_start for rs, re_, _ in valid_reps):
            continue
        dur = b_end - b_start
        if dur <= BOUT_MAX_SECS:
            windows = [(b_start, b_end, b_start, b_end)]
        else:
            n = max(2, math.ceil(dur / (BOUT_MAX_SECS - BOUT_OVERLAP_SECS)))
            step = dur / n
            half = BOUT_OVERLAP_SECS / 2.0
            windows = []
            for k in range(n):
                owner_s = b_start + k * step
                owner_e = b_start + (k + 1) * step
                ws = max(b_start, owner_s - (half if k > 0 else 0.0))
                we = min(b_end, owner_e + (half if k < n - 1 else 0.0))
                windows.append((ws, we, owner_s, owner_e))
        for ws, we, owner_s, owner_e in windows:
            ws_r, we_r = round(ws, 4), round(we, 4)
            os_r, oe_r = round(owner_s, 4), round(owner_e, 4)
            attached_reps = [(rs, re_, m) for rs, re_, m in valid_reps if rs < we - 1e-6 and re_ > ws + 1e-6]
            if not attached_reps:
                continue
            movements = []
            for _, _, m in attached_reps:
                if m not in movements:
                    movements.append(m)
            overlapping_confs = [
                rec for rec in valid_confs
                if float(rec["start_secs"]) < we and float(rec["end_secs"]) > ws
            ]
            bouts.append({
                "start_sec": ws_r,
                "end_sec": we_r,
                "owner_start_sec": os_r,
                "owner_end_sec": oe_r,
                "movements": movements,
                "reps": attached_reps,
                "confirmations": overlapping_confs,
            })
    return bouts


def match_confirmation(rep_start, rep_end, movement, reps, confirmations):
    """Compare a rep event against active confirmed performance_records."""
    rec = None
    for cand in confirmations or ():
        if not isinstance(cand, dict) or cand.get("status") != "confirmed":
            continue
        cs, ce = cand.get("start_secs"), cand.get("end_secs")
        if _valid(cs, ce) and float(cs) < rep_end <= float(ce) + 1e-6:
            rec = cand
            break
    if rec is None:
        return "unconfirmed", None
    rec_id = rec.get("id")
    outcome = (rec.get("outcome") or "completed").strip().lower()
    if outcome == "rest":
        return "rest_override", rec_id
    if outcome == "incomplete":
        return "confirmed_incomplete", rec_id
    rec_mov = _norm_movement(rec.get("movement"))
    rep_mov = _norm_movement(movement)
    if rec_mov and rec_mov != rep_mov:
        return "confirmed_movement_mismatch", rec_id
    confirmed_reps = rec.get("reps")
    if confirmed_reps is None:
        return "confirmed_interval", rec_id
    cs, ce = float(rec["start_secs"]), float(rec["end_secs"])
    target_mov = rec_mov or rep_mov
    observed = sum(
        1 for _, re_, m in (reps or ())
        if cs < re_ <= ce + 1e-6 and _norm_movement(m) == target_mov
    )
    return ("confirmed_exact", rec_id) if observed == confirmed_reps else ("confirmed_count_mismatch", rec_id)


def _acc_series(times, points, clip_start, clip_end, core_start, core_end):
    """Slice raw 50Hz chest accelerometer samples over the padded clip window."""
    i, j = bisect.bisect_left(times, clip_start), bisect.bisect_left(times, clip_end)
    clip_samples = points[i:j]
    if not clip_samples:
        return None
    continuous_core = _chest(times, points, core_start, core_end)["acc_x"] is not None
    return {
        "clip_start_sec": round(float(clip_start), 4),
        "clip_end_sec": round(float(clip_end), 4),
        "core_start_sec": round(float(core_start), 4),
        "core_end_sec": round(float(core_end), 4),
        "continuous_core": continuous_core,
        "stream_ids": sorted({p[2] for p in clip_samples if p[2] is not None}),
        "samples": [
            [round(p[0] - clip_start, 4), round(p[1][0], 5), round(p[1][1], 5), round(p[1][2], 5)]
            for p in clip_samples
        ],
    }


def _write_json(path, payload):
    Path(path).write_text(json.dumps(payload, ensure_ascii=False, allow_nan=False), encoding="utf-8")


def _duration(video):
    seconds = float(subprocess.check_output([
        "ffprobe", "-v", "error", "-select_streams", "v:0", "-show_entries",
        "stream=duration", "-of", "csv=p=0", str(video),
    ], stderr=subprocess.PIPE))
    if not _valid(0, seconds):
        raise ValueError("영상 길이가 올바르지 않습니다.")
    return seconds


def _clip(video, start, end, path):
    # Accurate seeks require decoding from the preceding keyframe.
    subprocess.run([
        "ffmpeg", "-loglevel", "error", "-nostdin", "-n", "-ss", str(start), "-i", str(video),
        "-t", f"{end-start:.6f}", "-vf", CLIP_VF, "-map", "0:v:0", "-map_metadata", "-1", "-map_chapters", "-1",
        "-an", "-sn", "-c:v", "libx264", "-threads", "3", "-pix_fmt", "yuv420p",
        "-preset", "veryfast", "-crf", "19", "-movflags", "+faststart", str(path),
    ], check=True, stderr=subprocess.PIPE)
    if abs(_duration(path) - (end - start)) > .07:
        raise ValueError("추출 길이 불일치")


def _camera(path, core_start=0.0, core_end=None, allow_static=False):
    cmd = ["ffmpeg", "-loglevel", "error", "-nostdin"]
    if core_start > 1e-6 or core_end is not None:
        cmd.extend(["-ss", f"{core_start:.6f}"])
    cmd.extend(["-i", str(path)])
    if core_end is not None:
        cmd.extend(["-t", f"{core_end - core_start:.6f}"])
    cmd.extend([
        "-vf", "fps=10,scale=40:72:flags=area,format=gray", "-f", "rawvideo", "-pix_fmt", "gray", "-",
    ])
    pixels = subprocess.check_output(cmd, stderr=subprocess.PIPE)
    size = 40 * 72
    if len(pixels) < 2 * size or len(pixels) % size:
        raise ValueError("비교할 영상 프레임 부족")
    frames = [pixels[i:i+size] for i in range(0, len(pixels), size)]
    bands = [0.0] * 8
    blank = [max(frame) < 10 for frame in frames]
    if all(blank):
        raise ValueError("영상 움직임 없음")
    for j, (a, b) in enumerate(zip(frames, frames[1:])):
        if blank[j] or blank[j+1]:
            continue
        for i, (left, right) in enumerate(zip(a, b)):
            bands[i // 360] += max(0, abs(left - right) - 4)
    total = sum(bands)
    if not total:
        if allow_static:
            return {**{f"video_{i}": 0.0 for i in range(8)}, "black_frames_10fps": sum(blank)}
        raise ValueError("영상 움직임 없음")
    return {**{f"video_{i}": round(x / total, 6) for i, x in enumerate(bands)},
            "black_frames_10fps": sum(blank)}


def clock_segments(chunks):
    # Match the timeline API: omit unmapped chunks without filling their gaps.
    values = (tuple(row.get(k) for k in CLOCK_FIELDS) for row in chunks if isinstance(row, dict))
    segments = sorted({(a, b, c, d) for a, b, c, d in values if _valid(a, b) and _valid(c, d)})
    if not segments:
        raise ValueError("시간 매핑 누락")
    if any(a[1] > b[0] + .001 or a[3] > b[2] + .001 for a, b in zip(segments, segments[1:])):
        raise ValueError("시간 매핑 충돌")
    return segments


def _acceleration(sensor, chunks):
    """Map every capture sample inside its own verified half-open segment."""
    segments = clock_segments(chunks)
    starts = [s[0] for s in segments]
    points = []
    with sensor.open(encoding="utf-8") as f:
        meta = json.loads(f.readline())
        if meta["k"] != "meta" or meta["clock_source"] != "capture_clock":
            raise ValueError("센서 시각 기준 불일치")
        end = None
        for line in f:
            packet = json.loads(line)
            if packet["k"] == "end":
                end = packet
                break
            if packet["k"] != "acc":
                continue
            t, dt = packet["t"], packet["dt"]
            if not _number(t) or not _valid(0, dt):
                raise ValueError("센서 시각 오류")
            for i, xyz in enumerate(packet["v"]):
                ms = t + i * dt
                j = bisect.bisect_right(starts, ms / 1000) - 1
                if j < 0:
                    continue
                a, b, c, d = segments[j]
                if ms / 1000 >= b:
                    continue
                if len(xyz) != 3 or not all(_number(n) for n in xyz):
                    raise ValueError("가속도 값 오류")
                media = c + (ms / 1000 - a) * (d - c) / (b - a)
                points.append((ms, media, xyz, packet.get("stream_id")))
    if not end or not _valid(0, end["t"]):
        raise ValueError("센서 종료 시각 누락")
    pauses = [(p["start_offset_ms"], p["end_offset_ms"]) for p in end.get("pause_intervals") or []]
    kept = [(ts, v, stream) for ms, ts, v, stream in points
            if ms < end["t"] and not any(a <= ms < b for a, b in pauses)]
    kept.sort(key=lambda p: p[0])
    return [p[0] for p in kept], kept


def _chest(times, points, start, end):
    i, j = bisect.bisect_left(times, start), bisect.bisect_left(times, end)
    samples = points[i:j]
    gaps = [start] + times[i:j] + [end]
    if (len(samples) < (end - start) * 35 or len({p[2] for p in samples}) != 1
            or any(b - a > .15 for a, b in zip(gaps, gaps[1:]))):
        return dict.fromkeys(ACC)
    data = [p[1] for p in samples]
    axes = list(zip(*data))
    values = [statistics.median(axis) for axis in axes]
    values.extend(statistics.pstdev(axis) for axis in axes)
    values.append(statistics.pstdev(math.hypot(*v) for v in data))
    return dict(zip(ACC, (round(n, 5) for n in values)))


def extract(video, sensor, chunks, reps, dest, *, rest_spans=(), confirmations=(), anchors=(),
            pad_secs=CLIP_PAD_SECS, bout_lookup=None):
    """Write to a fresh session staging directory. Sensor identity is verified by caller."""
    length = _duration(video)
    cuts = pause_boundaries(chunks)
    rows, warnings = [], []
    times, points = [], []
    if sensor is not None:
        try:
            times, points = _acceleration(sensor, chunks)
        except (OSError, ValueError, KeyError, TypeError, OverflowError):
            warnings.append("센서 형식 또는 영상 시간 매핑 오류로 가속도를 제외했습니다.")
    if not points and not warnings:
        warnings.append("가속도 데이터가 없어 영상만 사용했습니다.")

    (dest / "clips").mkdir(mode=0o700, exist_ok=True)
    acc_dir = dest / "acc"
    acc_dir.mkdir(mode=0o700, exist_ok=True)
    wrote_acc = False

    def _emit_acc(key, clip_start, clip_end, core_start, core_end):
        nonlocal wrote_acc
        series = _acc_series(times, points, clip_start, clip_end, core_start, core_end)
        if series is None:
            return ""
        rel = f"acc/{key}.json"
        _write_json(dest / rel, series)
        wrote_acc = True
        return rel

    for index, (start, end, label) in enumerate(reps, 1):
        key = f"r{index:05d}"
        if not _valid(start, end) or end > length + 1e-6:
            warnings.append(f"{key} 영상 범위를 벗어난 반복 제외")
            continue
        clip_start, clip_end = _padded_bounds(start, end, pad_secs, length, cuts)
        core_offset_start = round(start - clip_start, 4)
        core_offset_end = round(end - clip_start, 4)
        filename = f"clips/{key}.mp4"
        path = dest / filename
        try:
            _clip(video, clip_start, clip_end, path)
            motion = _camera(path, core_offset_start, core_offset_end, allow_static=False)
        except (subprocess.CalledProcessError, ValueError) as exc:
            path.unlink(missing_ok=True)
            reason = "영상 변환 오류" if isinstance(exc, subprocess.CalledProcessError) else str(exc)
            warnings.append(f"{key} 제외 · {reason}")
            continue
        acc_file = _emit_acc(key, clip_start, clip_end, start, end)
        conf_status, _ = match_confirmation(start, end, label, reps, confirmations)
        bout_id = bout_lookup(start, end) if bout_lookup else ""
        rows.append(dict(
            id=key, movement=label, start_sec=start, end_sec=end,
            seconds=round(end - start, 4), clip=filename,
            **motion, **_chest(times, points, start, end),
            sample_kind="rep", clip_start_sec=clip_start, clip_end_sec=clip_end,
            core_offset_start=core_offset_start, core_offset_end=core_offset_end,
            clip_fps=CLIP_FPS, acc_file=acc_file, confirmation_status=conf_status,
            tracking_boxes=count_anchors(anchors, clip_start, clip_end),
            bout_id=bout_id, rest_source="",
        ))

    for index, (start, end, label, rest_source) in enumerate(rest_spans, 1):
        key = f"n{index:05d}"
        if not _valid(start, end) or end > length + 1e-6:
            warnings.append(f"{key} 영상 범위를 벗어난 휴식 제외")
            continue
        clip_start, clip_end = round(float(start), 4), round(float(end), 4)
        core_dur = round(clip_end - clip_start, 4)
        filename = f"clips/{key}.mp4"
        path = dest / filename
        try:
            _clip(video, clip_start, clip_end, path)
            motion = _camera(path, 0.0, core_dur, allow_static=True)
        except (subprocess.CalledProcessError, ValueError) as exc:
            path.unlink(missing_ok=True)
            reason = "영상 변환 오류" if isinstance(exc, subprocess.CalledProcessError) else str(exc)
            warnings.append(f"{key} 제외 · {reason}")
            continue
        acc_file = _emit_acc(key, clip_start, clip_end, clip_start, clip_end)
        conf_status = "confirmed_rest" if rest_source == "confirmed_rest" else "unconfirmed"
        rows.append(dict(
            id=key, movement=label, start_sec=clip_start, end_sec=clip_end,
            seconds=core_dur, clip=filename,
            **motion, **_chest(times, points, clip_start, clip_end),
            sample_kind="rest", clip_start_sec=clip_start, clip_end_sec=clip_end,
            core_offset_start=0.0, core_offset_end=core_dur,
            clip_fps=CLIP_FPS, acc_file=acc_file, confirmation_status=conf_status,
            tracking_boxes=count_anchors(anchors, clip_start, clip_end),
            bout_id="", rest_source=rest_source,
        ))

    if not wrote_acc:
        acc_dir.rmdir()
    missing = sum(r["acc_x"] is None for r in rows)
    if points and missing:
        warnings.append(f"가속도 표본이 부족하거나 불연속인 {missing}개 구간은 영상만 사용했습니다.")
    return rows, warnings


def extract_bouts(video, sensor, chunks, bouts, anchors, dest):
    """Extract padded 720p CFR 30fps continuous bout clips and raw ACC series."""
    length = _duration(video)
    cuts = pause_boundaries(chunks)
    warnings = []
    times, points = [], []
    if sensor is not None:
        try:
            times, points = _acceleration(sensor, chunks)
        except (OSError, ValueError, KeyError, TypeError, OverflowError):
            pass

    bout_dir = dest / "bouts"
    bout_dir.mkdir(mode=0o700, exist_ok=True)
    bout_rows = []
    for index, bout in enumerate(bouts or (), 1):
        bkey = f"b{index:05d}"
        b_start, b_end = float(bout["start_sec"]), float(bout["end_sec"])
        if not _valid(b_start, b_end) or b_end > length + 1e-6:
            warnings.append(f"{bkey} 영상 범위를 벗어난 구간 제외")
            continue
        clip_start, clip_end = _padded_bounds(b_start, b_end, BOUT_PAD_SECS, length, cuts)
        clip_rel = f"bouts/{bkey}.mp4"
        clip_path = dest / clip_rel
        try:
            _clip(video, clip_start, clip_end, clip_path)
        except (subprocess.CalledProcessError, ValueError) as exc:
            clip_path.unlink(missing_ok=True)
            reason = "영상 변환 오류" if isinstance(exc, subprocess.CalledProcessError) else str(exc)
            warnings.append(f"{bkey} 제외 · {reason}")
            continue
        series = _acc_series(times, points, clip_start, clip_end, b_start, b_end)
        acc_rel = ""
        if series is not None:
            acc_rel = f"bouts/{bkey}_acc.json"
            _write_json(dest / acc_rel, series)
        bout_rows.append({
            "id": bkey,
            "clip": clip_rel,
            "acc_file": acc_rel,
            "start_sec": round(b_start, 4),
            "end_sec": round(b_end, 4),
            "owner_start_sec": round(float(bout.get("owner_start_sec", b_start)), 4),
            "owner_end_sec": round(float(bout.get("owner_end_sec", b_end)), 4),
            "clip_start_sec": clip_start,
            "clip_end_sec": clip_end,
            "core_offset_start": round(b_start - clip_start, 4),
            "core_offset_end": round(b_end - clip_start, 4),
            "clip_fps": CLIP_FPS,
            "movements": list(bout["movements"]),
            "tracking_boxes": count_anchors(anchors, clip_start, clip_end),
            "rep_events": [
                {
                    "movement": m,
                    "start_sec": round(float(rs), 4),
                    "end_sec": round(float(re_), 4),
                    "local_start_sec": round(float(rs) - clip_start, 4),
                    "local_end_sec": round(float(re_) - clip_start, 4),
                }
                for rs, re_, m in bout["reps"]
            ],
            "confirmed_records": [
                {
                    "id": c.get("id"),
                    "movement": c.get("movement"),
                    "outcome": c.get("outcome"),
                    "reps": c.get("reps"),
                    "start_sec": c.get("start_secs"),
                    "end_sec": c.get("end_secs"),
                }
                for c in bout["confirmations"]
            ],
        })
    if not bout_rows:
        bout_dir.rmdir()
    return bout_rows, warnings


def chunk_events(chunks):
    """Older records may have only identified, chunk-local cycles. Match workout_progress_fallback.go."""
    mapped = []
    for chunk in chunks:
        obs = chunk.get("movement_observations") or {}
        a, b = chunk.get("media_start_secs"), chunk.get("media_end_secs")
        if (chunk.get("status") != "COMPLETED" or not _valid(a, b) or not isinstance(obs, dict)
                or obs.get("target_state") != "identified" or obs.get("activity_state") != "exercise"):
            continue
        duration = obs.get("duration_secs") or (b - a)
        if not _valid(0, duration):
            continue
        scale = (b-a)/duration if abs(b-a-duration) > .01 else 1
        for e in obs.get("events") or []:
            left, right = e.get("start_secs"), e.get("end_secs")
            if _valid(left, right) and right <= duration + .02:
                mapped.append(dict(e, start_secs=a+left*scale, end_secs=min(b, a+right*scale)))
    return events({"clock": "media", "intervals": [{"rep_events": mapped}]})
