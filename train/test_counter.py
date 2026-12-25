import io
import json
import tempfile
import unittest
from contextlib import redirect_stdout
from pathlib import Path

try:
    import numpy as np
    import onnxruntime  # noqa: F401
    import scipy  # noqa: F401
    import sklearn  # noqa: F401
    import torch  # noqa: F401
    import counter

    HAS_COUNTER_DEPS = True
except ImportError:
    HAS_COUNTER_DEPS = False


def _write_synthetic_bout(
    data_dir: Path,
    sid: str,
    bid: str,
    rep_specs: list[tuple[str, float, float, str]],
    *,
    duration: float = 12.0,
    media_offset: float = 10.0,
    with_acc: bool = True,
    coverage: float = 1.0,
    seed: int = 1,
):
    """Write a synthetic bout pose (.npz), optional 50Hz ACC json, bout metadata, and rows."""
    rng = np.random.default_rng(seed)
    sess_dir = data_dir / "sessions" / sid
    (sess_dir / "poses" / "bouts").mkdir(parents=True, exist_ok=True)
    (sess_dir / "bouts").mkdir(parents=True, exist_ok=True)

    fps = 30.0
    T = int(round(duration * fps))
    times = np.linspace(0.0, duration, T, dtype=np.float32)
    kp_rel = np.zeros((T, 17, 3), dtype=np.float32)
    kp_rel[:, :, 2] = 0.9
    kp_rel[:, 5, 1] = -0.9
    kp_rel[:, 6, 1] = -0.9

    acc_t = np.linspace(0.0, duration, int(round(duration * 50)), dtype=np.float32)
    acc_sig = np.zeros((len(acc_t), 3), dtype=np.float32)
    acc_sig[:, 1] = 0.98

    for mov, ls, le, dec in rep_specs:
        if dec == "reject":
            continue
        m_pose = (times >= ls) & (times <= le)
        if np.any(m_pose):
            phase = np.linspace(0.0, 2.0 * np.pi, int(m_pose.sum()), dtype=np.float32)
            if mov == "Squat":
                osc = np.sin(phase)
                kp_rel[m_pose, 5, 1] = -1.0 + 0.55 * osc
                kp_rel[m_pose, 6, 1] = -1.0 + 0.55 * osc
                kp_rel[m_pose, 11, 1] = 0.45 * osc
                kp_rel[m_pose, 12, 1] = 0.45 * osc
            elif mov == "Deadlift":
                osc = np.cos(phase)
                kp_rel[m_pose, 5, 0] = 0.85 * osc
                kp_rel[m_pose, 6, 0] = 0.85 * osc
                kp_rel[m_pose, 9, 1] = 0.7 + 0.65 * osc
                kp_rel[m_pose, 10, 1] = 0.7 + 0.65 * osc
        m_acc = (acc_t >= ls) & (acc_t <= le)
        if np.any(m_acc):
            p_acc = np.linspace(0.0, 2.0 * np.pi, int(m_acc.sum()), dtype=np.float32)
            if mov == "Squat":
                acc_sig[m_acc, 1] = 0.98 + 0.7 * np.sin(p_acc)
            elif mov == "Deadlift":
                acc_sig[m_acc, 0] = 0.9 * np.cos(p_acc)

    kp_rel[:, :, :2] += rng.normal(0.0, 0.015, size=(T, 17, 2)).astype(np.float32)
    present = np.ones((T,), dtype=bool)
    if coverage < 1.0:
        n_keep = max(1, int(round(T * coverage)))
        present[n_keep:] = False

    pose_rel = f"sessions/{sid}/poses/bouts/{bid}.npz"
    np.savez_compressed(
        data_dir / pose_rel,
        keypoints_rel=kp_rel,
        target_present=present,
        frame_times=times,
        target_coverage=np.float32(coverage),
    )

    acc_rel = ""
    if with_acc:
        acc_rel = f"sessions/{sid}/bouts/{bid}_acc.json"
        acc_sig = acc_sig + rng.normal(0.0, 0.02, size=acc_sig.shape).astype(np.float32)
        samples = [
            [round(float(acc_t[i]), 4), round(float(acc_sig[i, 0]), 4),
             round(float(acc_sig[i, 1]), 4), round(float(acc_sig[i, 2]), 4)]
            for i in range(len(acc_t))
        ]
        (data_dir / acc_rel).write_text(json.dumps({"samples": samples}))

    rep_events = []
    rows = []
    for idx, (mov, ls, le, dec) in enumerate(rep_specs):
        rep_events.append({
            "movement": mov,
            "start_sec": ls + media_offset,
            "end_sec": le + media_offset,
            "local_start_sec": ls,
            "local_end_sec": le,
        })
        rows.append({
            "id": f"{sid}_{bid}_{idx}",
            "session_id": sid,
            "bout_id": bid,
            "movement": mov,
            "original_movement": mov,
            "decision": dec,
            "start_sec": ls + media_offset,
            "end_sec": le + media_offset,
        })

    bout = {
        "id": bid,
        "clip": f"sessions/{sid}/bouts/{bid}.mp4",
        "acc_file": acc_rel,
        "start_sec": media_offset + 2.0 if duration > 4.0 else media_offset,
        "end_sec": media_offset + duration - 2.0 if duration > 4.0 else media_offset + duration,
        "clip_start_sec": media_offset,
        "clip_end_sec": media_offset + duration,
        "rep_events": rep_events,
        "confirmed_records": [],
    }
    return bout, rows, {"pose_file": pose_rel, "target_coverage": coverage}


@unittest.skipUnless(HAS_COUNTER_DEPS, "ML counter deps required (run with train/.venv/bin/python)")
class CounterModelTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.data = Path(tmp.name)
        self.models = self.data / "models"

    def test_load_bout_tensors_resampling_acc_band_rms_and_low_coverage(self):
        reps = [("Squat", 2.0, 3.6, "accept"), ("Squat", 4.0, 5.6, "accept")]
        bout_acc, _, meta_acc = _write_synthetic_bout(self.data, "s1", "b1", reps, duration=8.0, with_acc=True, seed=1)
        t_acc = counter.load_bout_tensors(bout_acc, self.data, meta_acc["pose_file"])
        self.assertIsNotNone(t_acc)
        self.assertEqual(t_acc["x_pose"].shape[0], counter.POSE_FRAME_CHANNELS)
        self.assertEqual(t_acc["x_acc"].shape[0], counter.ACC_FRAME_CHANNELS)
        self.assertEqual(float(t_acc["has_acc"]), 1.0)
        self.assertGreater(float(t_acc["x_acc"][4].max()), 0.1)  # 50Hz band_rms populated
        self.assertAlmostEqual(float(t_acc["frame_times"][1] - t_acc["frame_times"][0]), 1.0 / counter.TARGET_FPS, places=4)

        bout_no_acc, _, meta_no_acc = _write_synthetic_bout(self.data, "s1", "b2", reps, duration=8.0, with_acc=False, seed=2)
        t_no_acc = counter.load_bout_tensors(bout_no_acc, self.data, meta_no_acc["pose_file"])
        self.assertEqual(float(t_no_acc["has_acc"]), 0.0)
        self.assertTrue(np.all(t_no_acc["x_acc"] == 0.0))

        _, _, meta_low = _write_synthetic_bout(self.data, "s1", "b_low", reps, duration=8.0, coverage=0.05, seed=3)
        self.assertIsNone(counter.load_bout_tensors(bout_no_acc, self.data, meta_low["pose_file"]))

    def test_resolve_reps_relabels_and_build_targets_masking_and_density_sum(self):
        bout = {
            "id": "b1",
            "clip_start_sec": 10.0,
            "rep_events": [
                {"movement": "Deadlift", "start_sec": 12.0, "end_sec": 13.5, "local_start_sec": 2.0, "local_end_sec": 3.5},
                {"movement": "Deadlift", "start_sec": 13.7, "end_sec": 15.2, "local_start_sec": 3.7, "local_end_sec": 5.2},
                {"movement": "Deadlift", "start_sec": 16.0, "end_sec": 17.5, "local_start_sec": 6.0, "local_end_sec": 7.5},
            ],
        }
        rows = [
            {"id": "r1", "bout_id": "b1", "original_movement": "Deadlift", "movement": "Squat", "decision": "accept", "start_sec": 12.0, "end_sec": 13.5},
            {"id": "r2", "bout_id": "b1", "original_movement": "Deadlift", "movement": "Squat", "decision": "accept", "start_sec": 13.7, "end_sec": 15.2},
            {"id": "r3", "bout_id": "b1", "original_movement": "Deadlift", "movement": "Deadlift", "decision": "reject", "start_sec": 16.0, "end_sec": 17.5},
        ]
        resolved = counter.resolve_bout_reps(bout, rows)
        self.assertEqual([r["movement"] for r in resolved], ["Squat", "Squat", "Deadlift"])
        self.assertEqual([r["decision"] for r in resolved], ["accept", "accept", "reject"])

        t_grid = np.arange(0.0, 10.0 + 1e-6, 1.0 / counter.TARGET_FPS, dtype=np.float32)
        present = np.ones_like(t_grid)
        tg = counter.build_bout_targets(t_grid, present, resolved, {"Rest": 0, "Squat": 1})
        # Exact density integral equals the 2 accepted reps.
        self.assertAlmostEqual(float(tg["density_target"].sum()), 2.0, places=4)
        # Rejected rep interval masked from both cls_mask and count_mask.
        rej = (t_grid >= 6.0) & (t_grid <= 7.5)
        self.assertTrue(np.all(tg["cls_mask"][rej] == 0.0))
        self.assertTrue(np.all(tg["count_mask"][rej] == 0.0))
        # Narrow 0.2s gap between same-movement reps masked from cls_mask, kept in count_mask.
        gap = (t_grid > 3.5) & (t_grid < 3.7)
        self.assertTrue(np.any(gap))
        self.assertTrue(np.all(tg["cls_mask"][gap] == 0.0))
        self.assertTrue(np.all(tg["count_mask"][gap] == 1.0))

    def test_decode_bout_predictions_multi_movement_glitch_and_boundary_peak(self):
        fps = counter.TARGET_FPS
        t_grid = np.arange(0.0, 10.0, 1.0 / fps, dtype=np.float32)
        T = len(t_grid)
        classes = ["Rest", "Squat", "Deadlift"]
        cls_logits = np.full((3, T), -4.0, dtype=np.float32)
        cls_logits[0, :] = 4.0  # Rest default
        # Squat segment with 2 reps (first right near boundary).
        s_mask = (t_grid >= 0.5) & (t_grid <= 4.0)
        cls_logits[0, s_mask] = -4.0
        cls_logits[1, s_mask] = 4.0
        # Short 0.2s glitch of Deadlift inside Rest.
        g_mask = (t_grid >= 5.0) & (t_grid <= 5.2)
        cls_logits[0, g_mask] = -4.0
        cls_logits[2, g_mask] = 4.0
        # Deadlift segment with 1 rep.
        d_mask = (t_grid >= 6.5) & (t_grid <= 9.0)
        cls_logits[0, d_mask] = -4.0
        cls_logits[2, d_mask] = 4.0

        peak_logits = np.full((T,), -5.0, dtype=np.float32)
        for center in (0.65, 2.8, 7.8):
            idx = int(round(center * fps))
            peak_logits[max(0, idx - 1):min(T, idx + 2)] = 4.0
        density = np.zeros((T,), dtype=np.float32)
        density[int(round(0.65 * fps))] = 1.0
        density[int(round(2.8 * fps))] = 1.0
        density[int(round(7.8 * fps))] = 1.0

        decoded = counter.decode_bout_predictions(
            cls_logits, peak_logits, density, t_grid, np.ones_like(t_grid),
            classes, {"Squat": 1.5, "Deadlift": 1.8},
        )
        self.assertEqual(decoded["totals_by_movement"], {"Deadlift": 1, "Squat": 2})
        self.assertEqual(decoded["total_reps"], 3)
        self.assertAlmostEqual(decoded["density_total_reps"], 3.0, places=3)
        self.assertEqual(len(decoded["segments"]), 2)

    def test_train_counter_eval_dynamic_onnx_parity_and_preview_isolation(self):
        catalog = {}
        all_rows = []
        pose_bouts_by_sid = {}
        seed = 10
        days = ("2026-12-10", "2026-12-11")
        for d_idx, day in enumerate(days):
            sid = f"WOD-CNT-{d_idx}"
            catalog[sid] = {"session_id": sid, "day": day, "status": "ready", "title": f"Day{d_idx}"}
            bouts = []
            pose_map = {}
            specs = [
                ("b00001", [("Squat", 1.5, 3.0, "accept"), ("Squat", 3.5, 5.0, "accept"), ("Deadlift", 6.0, 7.6, "accept")], True),
                ("b00002", [("Deadlift", 1.5, 3.1, "accept"), ("Deadlift", 3.6, 5.2, "accept")], False),
            ]
            for b_i, (bid, rep_specs, with_acc) in enumerate(specs):
                bout, rows, p_meta = _write_synthetic_bout(
                    self.data, sid, bid, rep_specs, duration=9.0, media_offset=10.0 + b_i * 20.0, with_acc=with_acc, seed=seed,
                )
                bouts.append(bout)
                all_rows.extend(rows)
                pose_map[bid] = p_meta
                seed += 1
            (self.data / "sessions" / sid / "bouts.json").write_text(json.dumps({"bouts": bouts}))
            pose_bouts_by_sid[sid] = pose_map

        with redirect_stdout(io.StringIO()):
            summary = counter.train_counter(
                all_rows, self.data, catalog, pose_bouts_by_sid, self.models,
                epochs=4, batch_size=4, lr=2e-3, device="cpu",
                min_class_samples=3, seed=42, export_onnx=True,
            )

        self.assertEqual(summary["classes"], ["Rest", "Deadlift", "Squat"])
        self.assertEqual(summary["selected_bouts"], 4)
        self.assertLess(summary["onnx_max_diff"], 1e-3)
        self.assertTrue((self.models / "counter_reviewed.pt").is_file())
        self.assertTrue((self.models / "counter_reviewed.onnx").is_file())

        meta = json.loads(Path(summary["path"]).read_text())
        self.assertEqual(meta["eval_holdout_day"], "2026-12-11")
        self.assertTrue(meta["evaluation"]["latest_day_holdout"]["evaluated"])
        self.assertTrue(meta["evaluation"]["cross_day_group_kfold"]["evaluated"])
        self.assertEqual(sorted(meta["trained_sessions"]), ["WOD-CNT-0", "WOD-CNT-1"])

        # Verify variable-length PyTorch vs ONNX parity (including a longer unseen bout length).
        test_bout = json.loads((self.data / "sessions/WOD-CNT-0/bouts.json").read_text())["bouts"][0]
        test_pose = pose_bouts_by_sid["WOD-CNT-0"]["b00001"]["pose_file"]
        sess_rows = [r for r in all_rows if r["session_id"] == "WOD-CNT-0"]
        res_pt = counter.predict_bout(test_bout, self.data, test_pose, self.models, session_id="WOD-CNT-0", use_onnx=False, session_rows=sess_rows)
        res_ox = counter.predict_bout(test_bout, self.data, test_pose, self.models, session_id="WOD-CNT-0", use_onnx=True, session_rows=sess_rows)
        self.assertEqual(res_pt["total_reps"], res_ox["total_reps"])
        self.assertAlmostEqual(res_pt["density_total_reps"], res_ox["density_total_reps"], places=3)
        self.assertEqual(res_ox["trained_state"], "trained")
        self.assertEqual(res_ox["accepted_total_reps"], 3)
        self.assertEqual(res_ox["auto_total_reps"], 3)
        self.assertEqual(res_ox["pending_reps"], 0)
        self.assertTrue(res_ox["has_acc"])

        # Preview mode writes separately and leaves counter_reviewed.json intact.
        before = (self.models / "counter_reviewed.json").read_bytes()
        pend_bout, pend_rows, pend_meta = _write_synthetic_bout(
            self.data, "WOD-CNT-1", "b00003", [("Squat", 1.5, 3.0, "pending"), ("Squat", 3.5, 5.0, "pending")],
            duration=12.0, media_offset=60.0, with_acc=False, seed=99,
        )
        b1_path = self.data / "sessions/WOD-CNT-1/bouts.json"
        b1_doc = json.loads(b1_path.read_text())
        b1_doc["bouts"].append(pend_bout)
        b1_path.write_text(json.dumps(b1_doc))
        pose_bouts_by_sid["WOD-CNT-1"]["b00003"] = pend_meta
        with redirect_stdout(io.StringIO()):
            prev = counter.train_counter(
                all_rows + pend_rows, self.data, catalog, pose_bouts_by_sid, self.models,
                preview=True, epochs=2, batch_size=4, device="cpu", min_class_samples=3, export_onnx=False,
            )
        self.assertEqual(Path(prev["path"]).name, "counter_preview.json")
        self.assertEqual((self.models / "counter_reviewed.json").read_bytes(), before)

        # N05: retrain with --no-onnx clears stale ONNX and refuses --use-onnx.
        with redirect_stdout(io.StringIO()):
            counter.train_counter(
                all_rows, self.data, catalog, pose_bouts_by_sid, self.models,
                epochs=2, batch_size=4, device="cpu", min_class_samples=3, export_onnx=False,
            )
        self.assertFalse((self.models / "counter_reviewed.onnx").exists())
        with self.assertRaises(ValueError):
            counter.predict_bout(test_bout, self.data, test_pose, self.models, session_id="WOD-CNT-0", use_onnx=True)

    def test_n02_ownership_n03_split_first_n08_acc_gap_and_n10_pending_separation(self):
        # N02: 200s bout split into overlapping windows assigns 99-100s rep exactly once,
        # and keeps two distinct boundary reps (98-99, 101-102) as 2 total.
        bouts = [
            {"id": "b1", "start_sec": 0.0, "end_sec": 102.5, "owner_start_sec": 0.0, "owner_end_sec": 100.0, "clip_start_sec": 0.0},
            {"id": "b2", "start_sec": 97.5, "end_sec": 200.0, "owner_start_sec": 100.0, "owner_end_sec": 200.0, "clip_start_sec": 95.5},
        ]
        own = counter.compute_bout_ownership(bouts)
        self.assertEqual(own["b1"], (0.0, 100.0, False))
        self.assertEqual(own["b2"], (100.0, 200.0, True))
        # Also handles legacy overlapping bouts without owner_* fields.
        legacy_own = counter.compute_bout_ownership([
            {"id": "b1", "start_sec": 0.0, "end_sec": 102.5},
            {"id": "b2", "start_sec": 97.5, "end_sec": 200.0},
        ])
        self.assertEqual(legacy_own["b1"][1], legacy_own["b2"][0])

        t_grid = np.arange(0.0, 10.0, 1.0 / counter.TARGET_FPS, dtype=np.float32)
        T = len(t_grid)
        classes = ["Rest", "Squat"]
        cls_logits = np.full((2, T), -4.0, dtype=np.float32)
        cls_logits[1, :] = 4.0
        peak_logits = np.full((T,), -5.0, dtype=np.float32)
        peak_logits[int(round(4.5 * counter.TARGET_FPS)) - 1:int(round(4.5 * counter.TARGET_FPS)) + 2] = 4.0
        density = np.zeros((T,), dtype=np.float32)
        density[int(round(4.5 * counter.TARGET_FPS))] = 1.0
        # Same predicted peak at media t=99.5: b1 owns [0, 100) (local 4.5), b2 owns [100, 200] (local >= 4.5).
        d1 = counter.decode_bout_predictions(cls_logits, peak_logits, density, t_grid, np.ones_like(t_grid), classes, {"Squat": 1.0}, owner_local_start=0.0, owner_local_end=4.5, end_inclusive=False)
        d2 = counter.decode_bout_predictions(cls_logits, peak_logits, density, t_grid, np.ones_like(t_grid), classes, {"Squat": 1.0}, owner_local_start=4.5, owner_local_end=10.0, end_inclusive=True)
        self.assertEqual(d1["total_reps"] + d2["total_reps"], 1)

        # Unlabeled padding outside owner span is masked in build_bout_targets.
        tg = counter.build_bout_targets(
            t_grid, np.ones_like(t_grid),
            [{"movement": "Squat", "decision": "accept", "local_start_sec": 3.0, "local_end_sec": 4.0}],
            {"Rest": 0, "Squat": 1},
            owner_local_start=2.0, owner_local_end=8.0, end_inclusive=True,
        )
        self.assertTrue(np.all(tg["cls_mask"][t_grid < 2.0] == 0.0))
        self.assertTrue(np.all(tg["count_mask"][t_grid > 8.0] == 0.0))

        # N03: _prepare_counter_train strictly ignores held-out day durations/counts.
        b_tr, r_tr, pm_tr = _write_synthetic_bout(self.data, "s_tr", "b1", [("Squat", 1.0, 2.0, "accept"), ("Squat", 2.5, 3.5, "accept"), ("Squat", 4.0, 5.0, "accept")], duration=8.0, seed=1)
        b_te_short, r_te_short, pm_te_s = _write_synthetic_bout(self.data, "s_te", "b1", [("Squat", 1.0, 2.0, "accept"), ("Long", 3.0, 6.0, "accept")], duration=8.0, seed=2)
        b_te_long, r_te_long, pm_te_l = _write_synthetic_bout(self.data, "s_te", "b2", [("Squat", 1.0, 5.0, "accept"), ("Squat", 5.5, 9.5, "accept"), ("Long", 10.0, 14.0, "accept")], duration=16.0, seed=3)
        raw_tr = [{
            "session_id": "s_tr", "bout_id": "b1", "day": "2026-12-10", "bout": b_tr,
            "reps": counter.resolve_bout_reps(b_tr, r_tr),
            "tensors": counter.load_bout_tensors(b_tr, self.data, pm_tr["pose_file"]),
            "owner_local_start": 0.0, "owner_local_end": 8.0, "end_inclusive": True,
        }]
        _, c1, m1, _, _, _ = counter._prepare_counter_train(raw_tr, {"accept"}, 3)
        self.assertEqual(c1, ["Rest", "Squat"])
        self.assertAlmostEqual(m1["Squat"], 1.0, places=3)
        # Held-out bout containing unseen class 'Long' is excluded cleanly.
        raw_te = [{
            "session_id": "s_te", "bout_id": "b2", "day": "2026-12-11", "bout": b_te_long,
            "reps": counter.resolve_bout_reps(b_te_long, r_te_long),
            "tensors": counter.load_bout_tensors(b_te_long, self.data, pm_te_l["pose_file"]),
            "owner_local_start": 0.0, "owner_local_end": 16.0, "end_inclusive": True,
        }]
        _, excl, unsup = counter._prepare_eval_bouts(raw_te, {"accept"}, c1)
        self.assertEqual(excl, 0)
        self.assertEqual(dict(unsup), {"Long": 1})

        # N08: gapped ACC in bout yields has_acc == 0.
        gap_acc = self.data / "sessions/s_tr/bouts/gap_acc.json"
        gap_acc.write_text(json.dumps({
            "samples": [[0.0, 0.0, 1.0, 0.0], [0.02, 0.0, 1.0, 0.0], [7.98, 0.0, 1.0, 0.0], [8.0, 0.0, 1.0, 0.0]],
        }))
        b_gap = dict(b_tr, acc_file="sessions/s_tr/bouts/gap_acc.json")
        t_gap = counter.load_bout_tensors(b_gap, self.data, pm_tr["pose_file"])
        self.assertEqual(float(t_gap["has_acc"]), 0.0)

        # N10: pending vs accepted separation in predict_bout.
        b_mix, r_mix, pm_mix = _write_synthetic_bout(
            self.data, "s_mix", "b1", [("Squat", 1.5, 3.0, "accept"), ("Squat", 4.0, 5.5, "pending")],
            duration=8.0, media_offset=10.0, with_acc=False, seed=9,
        )
        b_tr2, r_tr2, pm_tr2 = _write_synthetic_bout(
            self.data, "s_tr2", "b1", [("Squat", 1.5, 3.0, "accept"), ("Squat", 3.5, 5.0, "accept"), ("Squat", 5.5, 7.0, "accept")],
            duration=9.0, media_offset=30.0, with_acc=False, seed=10,
        )
        (self.data / "sessions/s_tr2/bouts.json").write_text(json.dumps({"bouts": [b_tr2]}))
        with redirect_stdout(io.StringIO()):
            counter.train_counter(
                r_tr2, self.data,
                {"s_tr2": {"session_id": "s_tr2", "day": "2026-12-10", "status": "ready"}},
                {"s_tr2": {"b1": pm_tr2}}, self.models,
                epochs=1, batch_size=2, device="cpu", min_class_samples=3, export_onnx=False,
            )
        res_mix = counter.predict_bout(b_mix, self.data, pm_mix["pose_file"], self.models, session_id="s_mix", session_rows=r_mix)
        self.assertEqual(res_mix["accepted_total_reps"], 1)
        self.assertEqual(res_mix["auto_total_reps"], 2)
        self.assertEqual(res_mix["pending_reps"], 1)
        self.assertFalse(res_mix["review_complete"])

        # Legacy v1 counter metadata (missing feature_version, mismatched pose_channels) is rejected cleanly.
        legacy_meta = {
            "classes": ["Rest", "Squat"],
            "artifacts": {"pt": "counter_reviewed.pt", "onnx": ""},
            "config": {"preprocess_version": 1, "pose_channels": 85, "acc_channels": 6},
        }
        self.assertFalse(counter.is_compatible_model(legacy_meta))
        (self.models / "counter_reviewed.json").write_text(json.dumps(legacy_meta))
        with self.assertRaises(ValueError) as ctx:
            counter.predict_bout(b_mix, self.data, pm_mix["pose_file"], self.models, session_id="s_mix", session_rows=r_mix)
        self.assertIn("재학습", str(ctx.exception))

    def test_n02_bout_spans_boundary_long_reps_and_c02_cv_label_alignment(self):
        import features

        # N02: 200s bout split into [0, 102.5] / [97.5, 200] with middle rep variants:
        # 99-100s, 95-103s (ends past 102.5!), and 99-101s (straddles owner boundary 100s).
        for mid_s, mid_e in ((99.0, 100.0), (95.0, 103.0), (99.0, 101.0)):
            reps = [(2.0, 3.0, "Squat"), (mid_s, mid_e, "Squat"), (150.0, 151.0, "Squat")]
            progress = {"clock": "media", "intervals": [{"activity": "exercise", "start_secs": 0.0, "end_secs": 200.0}]}
            spans = features.bout_spans(progress, reps)
            self.assertEqual(len(spans), 2, f"expected 2 windows for {(mid_s, mid_e)}")
            built_bouts = []
            for idx, sp in enumerate(spans, 1):
                built_bouts.append({
                    "id": f"b{idx:05d}",
                    "start_sec": sp["start_sec"],
                    "end_sec": sp["end_sec"],
                    "owner_start_sec": sp["owner_start_sec"],
                    "owner_end_sec": sp["owner_end_sec"],
                    "clip_start_sec": sp["start_sec"],
                    "rep_events": [
                        {
                            "movement": m,
                            "start_sec": rs,
                            "end_sec": re_,
                            "local_start_sec": round(rs - sp["start_sec"], 4),
                            "local_end_sec": round(re_ - sp["start_sec"], 4),
                        }
                        for rs, re_, m in sp["reps"]
                    ],
                })
            ownership = counter.compute_bout_ownership(built_bouts)
            total_owned_reps = 0
            for b in built_bouts:
                os_, oe_, end_inc = ownership[b["id"]]
                cs = b["clip_start_sec"]
                dur = b["end_sec"] - b["start_sec"]
                t_grid = np.arange(0.0, dur, 1.0 / counter.TARGET_FPS, dtype=np.float32)
                resolved = [dict(r, decision="accept") for r in b["rep_events"]]
                tg = counter.build_bout_targets(
                    t_grid, np.ones_like(t_grid), resolved, {"Rest": 0, "Squat": 1},
                    owner_local_start=round(os_ - cs, 6),
                    owner_local_end=round(oe_ - cs, 6),
                    end_inclusive=end_inc,
                )
                total_owned_reps += sum(
                    1 for r in resolved
                    if counter._in_owner_span(0.5 * (r["local_start_sec"] + r["local_end_sec"]), os_ - cs, oe_ - cs, end_inc)
                )
                # For 99-101s straddling 100s: owned frames inside [99, 100) in b1 must be Squat (1), NOT Rest (0).
                if (mid_s, mid_e) == (99.0, 101.0) and b["id"] == "b00001":
                    straddle = (t_grid >= 99.0) & (t_grid < 100.0) & (tg["cls_mask"] > 0.5)
                    self.assertTrue(np.any(straddle))
                    self.assertTrue(np.all(tg["cls_target"][straddle] == 1))
                    self.assertTrue(np.all(tg["count_mask"][straddle] == 0.0))
            self.assertEqual(total_owned_reps, 3, f"wrong rep total for {(mid_s, mid_e)}")

        # C02: per-fold integer class indices must be aligned by movement name before computing frame_macro_f1.
        dummy_decoded = {"segments": [], "total_reps": 0}
        ev_a = counter.evaluate_bout_prediction(
            dummy_decoded, [], np.array([0, 1]), np.array([0, 1]), np.array([1.0, 1.0]),
            ["Rest", "Squat"], {},
        )
        ev_b = counter.evaluate_bout_prediction(
            dummy_decoded, [], np.array([0, 1]), np.array([0, 0]), np.array([1.0, 1.0]),
            ["Rest", "Deadlift"], {},
        )
        agg = counter._aggregate_bout_metrics([ev_a, ev_b], [])
        self.assertAlmostEqual(agg["frame_macro_f1"], 0.6000, places=4)

    def test_d03_occluded_reps_excluded_from_eligibility_and_medians(self):
        # Exact D03 scenario: 12s clip, owner [2, 10], visible only [2, 4] (25% > 20%).
        # Three accepted Squat reps at 4.5-5.5, 6.5-7.5, 8.5-9.5 are 100% occluded.
        sid = "WOD-20261218-01D03TEST00000000000000000"
        sdir = self.data / "sessions" / sid
        (sdir / "poses/bouts").mkdir(parents=True)
        ft = np.arange(0.0, 12.0, 1.0 / 30.0, dtype=np.float32)
        pres = (ft >= 2.0) & (ft <= 4.0)
        kp = np.zeros((len(ft), 17, 3), dtype=np.float32)
        kp[pres, :, 2] = 0.9
        pose_rel = f"sessions/{sid}/poses/bouts/b00001.npz"
        np.savez_compressed(
            self.data / pose_rel,
            keypoints_rel=kp,
            target_present=pres,
            frame_times=ft,
            target_coverage=np.float32(0.25),
        )
        rep_events = [
            dict(movement="Squat", start_sec=s, end_sec=e, local_start_sec=s, local_end_sec=e)
            for s, e in ((4.5, 5.5), (6.5, 7.5), (8.5, 9.5))
        ]
        (sdir / "bouts.json").write_text(json.dumps({
            "version": 1,
            "bouts": [dict(
                id="b00001", start_sec=2.0, end_sec=10.0, clip_start_sec=0.0, clip_end_sec=12.0,
                owner_start_sec=2.0, owner_end_sec=10.0, rep_events=rep_events, acc_file="",
            )],
        }))
        rows = [
            dict(id=f"r{i}", session_id=sid, day="2026-12-18", movement="Squat",
                 decision="accept", start_sec=s, end_sec=e, bout_id="b00001")
            for i, (s, e) in enumerate(((4.5, 5.5), (6.5, 7.5), (8.5, 9.5)))
        ]
        cat = {sid: dict(session_id=sid, day="2026-12-18", status="ready")}
        pose_bouts = {sid: {"b00001": {"pose_file": pose_rel}}}
        with redirect_stdout(io.StringIO()):
            summary = counter.train_counter(
                rows, self.data, cat, pose_bouts, self.models,
                epochs=1, batch_size=2, device="cpu", min_class_samples=3, export_onnx=False,
            )
        self.assertEqual(summary["selected_bouts"], 0)
        self.assertEqual(summary["classes"], [])
        self.assertEqual(summary["skipped_occluded_reps"], {"Squat": 3})

        # Partial occlusion: 2 visible reps (dur=1.0s each) + 1 occluded rep (dur=10.0s) -> median must be 1.0s.
        t_grid = np.arange(0.0, 12.0, 1.0 / counter.TARGET_FPS, dtype=np.float32)
        pres_grid = (t_grid >= 0.0) & (t_grid <= 4.0)
        raw_item = {
            "owner_local_start": 0.0,
            "owner_local_end": 12.0,
            "end_inclusive": True,
            "tensors": {"frame_times": t_grid, "target_present": pres_grid.astype(np.float32)},
            "reps": [
                dict(movement="Squat", decision="accept", local_start_sec=0.5, local_end_sec=1.5),
                dict(movement="Squat", decision="accept", local_start_sec=2.0, local_end_sec=3.0),
                dict(movement="Squat", decision="accept", local_start_sec=5.0, local_end_sec=11.0),
            ],
        }
        prep, cls, med, _, _, occ = counter._prepare_counter_train([raw_item], {"accept"}, min_class_samples=2)
        self.assertEqual(len(prep), 1)
        self.assertEqual(cls, ["Rest", "Squat"])
        self.assertAlmostEqual(med["Squat"], 1.0, places=3)
        self.assertEqual(occ, {"Squat": 1})

    def test_d08_separates_supported_only_metrics_and_masked_false_positives(self):
        true_reps = [
            dict(movement="Squat", decision="accept", local_start_sec=1.0, local_end_sec=2.0),
            dict(movement="Deadlift", decision="accept", local_start_sec=4.0, local_end_sec=5.0),
            dict(movement="Squat", decision="reject", local_start_sec=6.0, local_end_sec=7.0),
        ]
        decoded = {
            "segments": [dict(movement="Squat", rep_times=[1.5, 4.5, 6.5])],
            "total_reps": 3,
        }
        ev = counter.evaluate_bout_prediction(
            decoded, true_reps, np.array([0, 1]), np.array([0, 1]), np.array([1.0, 1.0]),
            ["Rest", "Squat"], {"Squat": 1.0},
        )
        agg = counter._aggregate_bout_metrics([ev], ["Rest", "Squat"])
        self.assertAlmostEqual(agg["rep_mae"], 2.0, places=4)
        self.assertAlmostEqual(agg["supported_only"]["rep_mae"], 0.0, places=4)
        self.assertAlmostEqual(agg["supported_only"]["timing_f1"], 1.0, places=4)
        self.assertEqual(agg["masked_false_positives"], {
            "total": 2,
            "on_unsupported": 1,
            "on_rejected": 1,
            "on_occluded": 0,
            "by_predicted_movement": {"Squat": 2},
        })

    def test_n02_resolve_bout_reps_recovers_missing_overlapping_reps_from_rows(self):
        # Older v2 bout exported only 1 rep (90-92s) and omitted 95-103s and straddling 99-101s.
        bout = {
            "id": "b00001",
            "start_sec": 0.0,
            "end_sec": 102.5,
            "clip_start_sec": 0.0,
            "clip_end_sec": 104.5,
            "rep_events": [
                dict(movement="Squat", start_sec=90.0, end_sec=92.0, local_start_sec=90.0, local_end_sec=92.0),
            ],
        }
        rows = [
            dict(id="r1", movement="Squat", original_movement="Squat", decision="accept", start_sec=90.0, end_sec=92.0, bout_id="b00001"),
            dict(id="r2", movement="Squat", original_movement="Squat", decision="accept", start_sec=95.0, end_sec=103.0, bout_id="b00001"),
            dict(id="r3", movement="Squat", original_movement="Squat", decision="accept", start_sec=99.0, end_sec=101.0, bout_id="b00002"),
            dict(id="rest1", movement="Rest", original_movement="Rest", decision="accept", start_sec=80.0, end_sec=85.0, rest_source="observed_rest"),
        ]
        resolved = counter.resolve_bout_reps(bout, rows)
        self.assertEqual([(r["start_sec"], r["end_sec"]) for r in resolved], [(90.0, 92.0), (95.0, 103.0), (99.0, 101.0)])
        t_grid = np.arange(0.0, 104.5, 1.0 / counter.TARGET_FPS, dtype=np.float32)
        tg = counter.build_bout_targets(
            t_grid, np.ones_like(t_grid), resolved, {"Rest": 0, "Squat": 1},
            owner_local_start=0.0, owner_local_end=100.0, end_inclusive=False,
        )
        straddle = (t_grid >= 99.0) & (t_grid < 100.0) & (tg["cls_mask"] > 0.5)
        self.assertTrue(np.any(straddle))
        self.assertTrue(np.all(tg["cls_target"][straddle] == 1))
        self.assertTrue(np.all(tg["count_mask"][straddle] == 0.0))

    def test_m1_balanced_weights_sampling_window_bias_and_confidence_gate(self):
        def _fake_item(T: int, ex_idx: int, ex_frames: int) -> dict:
            cls_t = np.zeros((T,), dtype=np.int64)
            if ex_idx > 0 and ex_frames > 0:
                cls_t[-ex_frames:] = ex_idx
            return {
                "tensors": {
                    "x_pose": np.zeros((counter.POSE_FRAME_CHANNELS, T), dtype=np.float32),
                    "x_acc": np.zeros((counter.ACC_FRAME_CHANNELS, T), dtype=np.float32),
                    "has_acc": 0.0,
                },
                "targets": {
                    "cls_target": cls_t,
                    "cls_mask": np.ones((T,), dtype=np.float32),
                    "peak_target": np.zeros((T,), dtype=np.float32),
                    "density_target": np.zeros((T,), dtype=np.float32),
                    "count_mask": np.ones((T,), dtype=np.float32),
                },
            }

        # 20 majority Double-under bouts (class 1) + 2 minority Front Squat bouts (class 2), Rest dominates.
        items = [_fake_item(300, 1, 20) for _ in range(20)] + [_fake_item(300, 2, 20) for _ in range(2)]
        weights = counter._compute_frame_class_weights(items, 3)
        self.assertTrue(bool(torch.isfinite(weights).all()))
        self.assertGreaterEqual(float(weights[0].item()), 0.80)
        self.assertGreater(float(weights[2].item()), float(weights[1].item()))
        self.assertGreaterEqual(float(weights[1].item()), 0.4)
        self.assertLessEqual(float(weights[2].item()), 3.0)

        sample_counts = counter._compute_bout_sampling_counts(items, 3)
        self.assertEqual(len(sample_counts), len(items))
        self.assertGreater(min(sample_counts[20:]), max(sample_counts[:20]))

        # Active-rep window bias on a long bout with exercise frames only near t=350..370.
        long_it = _fake_item(400, 2, 50)
        long_it["targets"]["cls_target"][:] = 0
        long_it["targets"]["cls_target"][350:370] = 2
        rng = np.random.default_rng(7)
        for _ in range(10):
            _, _, _, w_cls, w_cm, _, _, _ = counter._sample_window(long_it, rng, active_bias=1.0)
            self.assertTrue(bool(np.any((w_cls > 0) & (w_cm > 0.5))))

        # Confidence gate drops uncertain ~0.30 multi-class confusion while preserving confident reps.
        fps = counter.TARGET_FPS
        t_grid = np.arange(0.0, 6.0, 1.0 / fps, dtype=np.float32)
        T = len(t_grid)
        classes = ["Rest", "Double-under", "Power Clean", "Squat"]
        uncertain_logits = np.zeros((4, T), dtype=np.float32)
        uncertain_logits[0, :] = 0.0
        uncertain_logits[1, :] = 0.35   # softmax ~ 0.32 (< 0.40)
        uncertain_logits[2, :] = 0.05
        uncertain_logits[3, :] = -0.1
        peak_logits = np.full((T,), -5.0, dtype=np.float32)
        for center in (1.5, 3.0, 4.5):
            idx = int(round(center * fps))
            peak_logits[max(0, idx - 1):min(T, idx + 2)] = 4.0
        density = np.zeros((T,), dtype=np.float32)
        density[int(round(1.5 * fps))] = 1.0
        dec_uncertain = counter.decode_bout_predictions(
            uncertain_logits, peak_logits, density, t_grid, np.ones_like(t_grid),
            classes, {"Double-under": 0.6, "Power Clean": 1.5, "Squat": 1.5},
        )
        self.assertEqual(dec_uncertain["total_reps"], 0)
        self.assertEqual(dec_uncertain["segments"], [])

        confident_logits = np.full((4, T), -4.0, dtype=np.float32)
        confident_logits[3, :] = 4.0
        dec_conf = counter.decode_bout_predictions(
            confident_logits, peak_logits, density, t_grid, np.ones_like(t_grid),
            classes, {"Double-under": 0.6, "Power Clean": 1.5, "Squat": 1.5},
        )
        self.assertEqual(dec_conf["totals_by_movement"], {"Squat": 3})

        # Verify load_counter_runtime works identically for Torch and ONNX.
        catalog = {}
        all_rows = []
        pose_bouts = {}
        seed = 30
        for d_idx, day in enumerate(("2026-12-10", "2026-12-11")):
            sid = f"WOD-M1-{d_idx}"
            catalog[sid] = {"session_id": sid, "day": day, "status": "ready", "title": f"M1-{d_idx}"}
            bout, rows, p_meta = _write_synthetic_bout(
                self.data, sid, "b00001",
                [("Squat", 1.5, 3.0, "accept"), ("Squat", 3.5, 5.0, "accept")],
                duration=8.0, media_offset=10.0, with_acc=True, seed=seed,
            )
            seed += 1
            (self.data / "sessions" / sid / "bouts.json").write_text(json.dumps({"bouts": [bout]}))
            all_rows.extend(rows)
            pose_bouts[sid] = {"b00001": p_meta}
        with redirect_stdout(io.StringIO()):
            counter.train_counter(
                all_rows, self.data, catalog, pose_bouts, self.models,
                epochs=2, batch_size=2, device="cpu", min_class_samples=2, seed=42, export_onnx=True,
            )
        meta = json.loads((self.models / "counter_reviewed.json").read_text())
        self.assertEqual(meta["config"]["min_cls_prob"], counter.DEFAULT_MIN_CLS_PROB)
        self.assertEqual(meta["config"]["min_segment_conf"], counter.DEFAULT_MIN_SEGMENT_CONF)
        self.assertTrue(meta["config"]["balanced_sampling"])

        rt_pt = counter.load_counter_runtime(self.models, use_onnx=False)
        rt_ox = counter.load_counter_runtime(self.models, use_onnx=True)
        b0 = json.loads((self.data / "sessions/WOD-M1-0/bouts.json").read_text())["bouts"][0]
        p0 = pose_bouts["WOD-M1-0"]["b00001"]["pose_file"]
        r_pt = counter.predict_bout(b0, self.data, p0, self.models, session_id="WOD-M1-0", runtime=rt_pt)
        r_ox = counter.predict_bout(b0, self.data, p0, self.models, session_id="WOD-M1-0", runtime=rt_ox)
        self.assertEqual(r_pt["backend"], "torch")
        self.assertEqual(r_ox["backend"], "onnx")
        self.assertEqual(r_pt["total_reps"], r_ox["total_reps"])
        self.assertAlmostEqual(r_pt["density_total_reps"], r_ox["density_total_reps"], places=3)

    def test_d03_partial_front_only_occlusion_excluded_and_center_visible_exact_density_1(self):
        t_grid = np.arange(0.0, 16.0, 1.0 / counter.TARGET_FPS, dtype=np.float32)
        reps = [
            dict(movement="Squat", decision="accept", local_start_sec=1.0, local_end_sec=5.0),
            dict(movement="Squat", decision="accept", local_start_sec=6.0, local_end_sec=10.0),
            dict(movement="Squat", decision="accept", local_start_sec=11.0, local_end_sec=15.0),
        ]
        # Front 1s only visible (25% visible >= 20%), center occluded -> excluded!
        pres_front = np.zeros_like(t_grid)
        for ls in (1.0, 6.0, 11.0):
            pres_front[(t_grid >= ls) & (t_grid < ls + 1.0)] = 1.0
        raw_front = {
            "owner_local_start": 0.0,
            "owner_local_end": 16.0,
            "end_inclusive": True,
            "tensors": {"frame_times": t_grid, "target_present": pres_front},
            "reps": reps,
        }
        prep_f, cls_f, _, _, _, occ_f = counter._prepare_counter_train([raw_front], {"accept"}, min_class_samples=3)
        self.assertEqual(prep_f, [])
        self.assertEqual(cls_f, [])
        self.assertEqual(occ_f, {"Squat": 3})
        tg_f = counter.build_bout_targets(t_grid, pres_front, reps, {"Rest": 0, "Squat": 1})
        self.assertEqual(float((tg_f["density_target"] * tg_f["count_mask"]).sum()), 0.0)

        # Center visible [2..4, 7..9, 12..14] -> included, exact density 1.0 per rep (total 3.0)!
        pres_ctr = np.zeros_like(t_grid)
        for ls in (2.0, 7.0, 12.0):
            pres_ctr[(t_grid >= ls) & (t_grid <= ls + 2.0)] = 1.0
        raw_ctr = {
            "owner_local_start": 0.0,
            "owner_local_end": 16.0,
            "end_inclusive": True,
            "tensors": {"frame_times": t_grid, "target_present": pres_ctr},
            "reps": reps,
        }
        prep_c, cls_c, _, _, _, occ_c = counter._prepare_counter_train([raw_ctr], {"accept"}, min_class_samples=3)
        self.assertEqual(len(prep_c), 1)
        self.assertEqual(cls_c, ["Rest", "Squat"])
        self.assertEqual(occ_c, {})
        tg_c = prep_c[0]["targets"]
        self.assertAlmostEqual(float((tg_c["density_target"] * tg_c["count_mask"]).sum()), 3.0, places=4)
        for ls, le in ((1.0, 5.0), (6.0, 10.0), (11.0, 15.0)):
            m = (t_grid >= ls) & (t_grid <= le)
            self.assertAlmostEqual(float((tg_c["density_target"][m] * tg_c["count_mask"][m]).sum()), 1.0, places=4)

    def test_e02_rest_variants_never_train_or_count_as_exercise(self):
        for label in ("Rest", "휴식", "rest"):
            sub = self.data / f"e02_{label}"
            sub.mkdir(parents=True, exist_ok=True)
            bout, rows, p_meta = _write_synthetic_bout(
                sub, "WOD-E02", "b00001",
                [("Squat", 1.5, 3.0, "accept"), ("Squat", 3.5, 5.0, "accept"), ("Squat", 5.5, 7.0, "accept")],
                duration=9.0, media_offset=10.0, with_acc=False, seed=4,
            )
            for r in rows:
                r["movement"] = label
                r["original_movement"] = "Squat"
            (sub / "sessions/WOD-E02/bouts.json").write_text(json.dumps({"bouts": [bout]}))
            cat = {"WOD-E02": {"session_id": "WOD-E02", "day": "2026-12-10", "status": "ready", "title": "E02"}}
            with redirect_stdout(io.StringIO()):
                summary = counter.train_counter(
                    rows, sub, cat, {"WOD-E02": {"b00001": p_meta}}, sub / "models",
                    epochs=1, batch_size=2, device="cpu", min_class_samples=3, export_onnx=False,
                )
            self.assertEqual(summary["selected_bouts"], 0, msg=label)
            self.assertEqual(summary["classes"], [], msg=label)
            resolved = counter.resolve_bout_reps(bout, rows)
            self.assertTrue(all(r["movement"] == "Rest" and r["original_movement"] == "Squat" for r in resolved), msg=label)
            ev = counter.evaluate_bout_prediction(
                {"segments": [], "total_reps": 0}, resolved,
                np.array([0]), np.array([0]), np.array([1.0]), ["Rest", "Squat"], {"Squat": 1.5},
            )
            self.assertEqual(ev["true_total"], 0, msg=label)

    def test_d06_load_bout_tensors_recomputes_core_coverage_on_legacy_npz(self):
        fps = 30.0
        T = 300  # 10s
        times = np.arange(T, dtype=np.float32) / fps
        kp_rel = np.zeros((T, 17, 3), dtype=np.float32)

        def _save_legacy(name: str, present_mask: np.ndarray, stale_cov: float) -> str:
            rel = f"sessions/s_d06/poses/bouts/{name}.npz"
            p = self.data / rel
            p.parent.mkdir(parents=True, exist_ok=True)
            np.savez_compressed(
                p,
                keypoints_rel=kp_rel,
                target_present=present_mask,
                frame_times=times,
                target_coverage=np.float32(stale_cov),
            )
            return rel

        bout = {"id": "b1", "clip_start_sec": 0.0, "start_sec": 2.0, "end_sec": 6.0, "core_offset_start": 2.0, "core_offset_end": 6.0}
        # Case A: core [2,6) is 25% visible (1.0s / 4.0s), full clip is 10% (stale_cov=0.10) -> PASSES >= 0.2!
        pres_a = (times >= 2.0) & (times < 3.0)
        rel_a = _save_legacy("case_a", pres_a, 0.10)
        loaded_a = counter.load_bout_tensors(bout, self.data, rel_a, min_coverage=0.2)
        self.assertIsNotNone(loaded_a)
        self.assertAlmostEqual(loaded_a["coverage"], 0.25, places=2)

        # Case B: core [2,6) is 10% visible (0.4s / 4.0s), full clip is 46% (stale_cov=0.46) -> REJECTED!
        pres_b = ((times >= 2.0) & (times < 2.4)) | (times < 2.0) | ((times >= 6.0) & (times < 8.2))
        rel_b = _save_legacy("case_b", pres_b, 0.46)
        self.assertIsNone(counter.load_bout_tensors(bout, self.data, rel_b, min_coverage=0.2))

    def test_d08_boundary_straddling_rejected_and_unsupported_spans_separated_from_supported_only(self):
        true_reps = [
            dict(movement="Squat", decision="accept", local_start_sec=1.0, local_end_sec=2.0),
            dict(movement="Deadlift", decision="accept", local_start_sec=9.0, local_end_sec=11.0),
        ]
        decoded = {"segments": [dict(movement="Squat", rep_times=[1.5, 9.5])], "total_reps": 2}
        ev = counter.evaluate_bout_prediction(
            decoded, true_reps, np.array([0, 1]), np.array([0, 1]), np.array([1.0, 1.0]),
            ["Rest", "Squat"], {"Squat": 1.0},
            owner_local_start=0.0, owner_local_end=10.0, end_inclusive=False,
        )
        agg = counter._aggregate_bout_metrics([ev], ["Rest", "Squat"])
        self.assertAlmostEqual(agg["rep_mae"], 1.0, places=4)
        self.assertAlmostEqual(agg["supported_only"]["rep_mae"], 0.0, places=4)
        self.assertAlmostEqual(agg["supported_only"]["timing_f1"], 1.0, places=4)
        self.assertEqual(agg["masked_false_positives"]["on_unsupported"], 1)

        # Same check for boundary-straddling rejected rep [9, 11].
        true_rej = [
            dict(movement="Squat", decision="accept", local_start_sec=1.0, local_end_sec=2.0),
            dict(movement="Squat", decision="reject", local_start_sec=9.0, local_end_sec=11.0),
        ]
        ev_r = counter.evaluate_bout_prediction(
            decoded, true_rej, np.array([0, 1]), np.array([0, 1]), np.array([1.0, 1.0]),
            ["Rest", "Squat"], {"Squat": 1.0},
            owner_local_start=0.0, owner_local_end=10.0, end_inclusive=False,
        )
        agg_r = counter._aggregate_bout_metrics([ev_r], ["Rest", "Squat"])
        self.assertAlmostEqual(agg_r["supported_only"]["rep_mae"], 0.0, places=4)
        self.assertEqual(agg_r["masked_false_positives"]["on_rejected"], 1)

    def test_e10_merged_short_occluded_or_low_conf_gap_suppresses_peak_and_density(self):
        fps = counter.TARGET_FPS
        t_grid = np.arange(0.0, 6.0, 1.0 / fps, dtype=np.float32)
        T = len(t_grid)
        classes = ["Rest", "Squat"]
        cls_logits = np.full((2, T), -4.0, dtype=np.float32)
        cls_logits[1, :] = 4.0
        peak_logits = np.full((T,), -5.0, dtype=np.float32)
        mid = int(round(3.0 * fps))
        peak_logits[mid - 1:mid + 2] = 4.0
        density = np.zeros((T,), dtype=np.float32)
        density[mid] = 1.0

        # Case (a): central 3 frames target_present=0 (short occluded gap merged across Squat).
        pres = np.ones((T,), dtype=np.float32)
        pres[mid - 1:mid + 2] = 0.0
        dec_occ = counter.decode_bout_predictions(
            cls_logits, peak_logits, density, t_grid, pres, classes, {"Squat": 1.5},
        )
        self.assertEqual(dec_occ["total_reps"], 0)
        self.assertEqual(dec_occ["density_total_reps"], 0.0)

        # Case (b): central 7 frames low-confidence logits (merged across Squat).
        low_logits = cls_logits.copy()
        low_logits[0, mid - 3:mid + 4] = 2.0
        low_logits[1, mid - 3:mid + 4] = -2.0
        dec_low = counter.decode_bout_predictions(
            low_logits, peak_logits, density, t_grid, np.ones((T,), dtype=np.float32), classes, {"Squat": 1.5},
        )
        self.assertEqual(dec_low["total_reps"], 0)
        self.assertEqual(dec_low["density_total_reps"], 0.0)

        # Case (c) E10 smoothing bleed: undetected frames toggling -3 -> +4 must NOT create a peak on valid neighbors.
        peak_neg = np.full((T,), -3.0, dtype=np.float32)
        peak_hi = peak_neg.copy()
        peak_hi[mid - 1:mid + 2] = 4.0
        dec_neg = counter.decode_bout_predictions(
            cls_logits, peak_neg, np.zeros((T,), dtype=np.float32), t_grid, pres, classes, {"Squat": 1.5},
        )
        dec_hi = counter.decode_bout_predictions(
            cls_logits, peak_hi, np.zeros((T,), dtype=np.float32), t_grid, pres, classes, {"Squat": 1.5},
        )
        self.assertEqual(dec_neg["total_reps"], 0)
        self.assertEqual(dec_hi["total_reps"], 0)
        self.assertEqual(dec_neg, dec_hi)

    def test_f01_overlapping_same_span_rows_bind_1to1_independent_of_order_and_preserve_mask(self):
        bout = {
            "id": "b1",
            "start_sec": 10.0, "end_sec": 18.0, "clip_start_sec": 10.0,
            "rep_events": [
                {"movement": "Squat", "start_sec": 12.5, "end_sec": 13.5, "local_start_sec": 2.5, "local_end_sec": 3.5},
                {"movement": "Deadlift", "start_sec": 12.5, "end_sec": 13.5, "local_start_sec": 2.5, "local_end_sec": 3.5},
                {"movement": "Squat", "start_sec": 15.0, "end_sec": 16.0, "local_start_sec": 5.0, "local_end_sec": 6.0},
            ],
        }
        r_sq1 = {"id": "sq1", "bout_id": "b1", "original_movement": "Squat", "movement": "Squat", "decision": "accept", "start_sec": 12.5, "end_sec": 13.5}
        r_dl1 = {"id": "dl1", "bout_id": "b1", "original_movement": "Deadlift", "movement": "Deadlift", "decision": "reject", "start_sec": 12.5, "end_sec": 13.5}
        r_sq2 = {"id": "sq2", "bout_id": "b1", "original_movement": "Squat", "movement": "Squat", "decision": "accept", "start_sec": 15.0, "end_sec": 16.0}

        t_grid = np.arange(0.0, 8.0, 1.0 / counter.TARGET_FPS, dtype=np.float32)
        present = np.ones_like(t_grid)
        results = []
        for rows in ([r_sq1, r_dl1, r_sq2], [r_dl1, r_sq1, r_sq2]):
            resolved = counter.resolve_bout_reps(bout, rows)
            raw_item = {
                "key": "s1:b1", "session_id": "s1", "bout_id": "b1", "day": "2026-12-18",
                "bout": bout, "reps": resolved,
                "tensors": {"frame_times": t_grid, "target_present": present},
                "owner_local_start": 0.0, "owner_local_end": 8.0, "end_inclusive": True,
            }
            prep3, cls3, _, _, counts3, _ = counter._prepare_counter_train([raw_item], {"accept"}, min_class_samples=3)
            self.assertEqual(counts3["Squat"], 2)
            self.assertEqual(prep3, [])
            self.assertEqual(cls3, [])

            prep2, cls2, _, _, counts2, _ = counter._prepare_counter_train([raw_item], {"accept"}, min_class_samples=2)
            self.assertEqual(counts2["Squat"], 2)
            self.assertEqual(cls2, ["Rest", "Squat"])
            tg = prep2[0]["targets"]
            inside = (t_grid >= 2.5) & (t_grid <= 3.5)
            # Co-located rejected Deadlift must NOT wipe accepted Squat's cls_mask or count_mask.
            self.assertTrue(np.all(tg["cls_mask"][inside] == 1.0))
            self.assertTrue(np.all(tg["count_mask"][inside] == 1.0))
            self.assertAlmostEqual(float(tg["density_target"].sum()), 2.0, places=4)
            results.append((resolved, float(tg["density_target"].sum())))

        self.assertEqual(results[0][0], results[1][0])
        self.assertEqual(results[0][1], results[1][1])

        # Ambiguous duplicate rows (same span, same original_movement, same bout_id, no sample_id) -> deferred pending.
        amb_bout = {
            "id": "b1", "start_sec": 10.0, "end_sec": 15.0, "clip_start_sec": 10.0,
            "rep_events": [
                {"movement": "Squat", "start_sec": 12.0, "end_sec": 13.0, "local_start_sec": 2.0, "local_end_sec": 3.0},
            ],
        }
        amb_rows = [
            {"id": "x1", "bout_id": "b1", "original_movement": "Squat", "movement": "Squat", "decision": "accept", "start_sec": 12.0, "end_sec": 13.0},
            {"id": "x2", "bout_id": "b1", "original_movement": "Squat", "movement": "Squat", "decision": "reject", "start_sec": 12.0, "end_sec": 13.0},
        ]
        amb_res = counter.resolve_bout_reps(amb_bout, amb_rows)
        self.assertEqual(len(amb_res), 1)
        self.assertTrue(amb_res[0]["ambiguous"])
        self.assertEqual(amb_res[0]["decision"], "pending")

    def test_d08_occluded_excluded_rep_separated_from_supported_only(self):
        fps = counter.TARGET_FPS
        t_grid = np.arange(0.0, 10.0, 1.0 / fps, dtype=np.float32)
        present = np.ones_like(t_grid)
        # Rep 2 (4.0..8.0s) has occluded center (only 4.0..4.8s visible, 20% edge).
        present[(t_grid >= 4.8) & (t_grid <= 8.0)] = 0.0
        true_reps = [
            dict(movement="Squat", decision="accept", local_start_sec=1.0, local_end_sec=2.0),
            dict(movement="Squat", decision="accept", local_start_sec=4.0, local_end_sec=8.0),
        ]
        decoded = {"segments": [dict(movement="Squat", rep_times=[1.5, 4.5])], "total_reps": 2}
        ev = counter.evaluate_bout_prediction(
            decoded, true_reps, np.array([0, 1]), np.array([0, 1]), np.array([1.0, 1.0]),
            ["Rest", "Squat"], {"Squat": 1.0},
            owner_local_start=0.0, owner_local_end=10.0, end_inclusive=True,
            frame_times=t_grid, target_present=present,
        )
        agg = counter._aggregate_bout_metrics([ev], ["Rest", "Squat"])
        self.assertAlmostEqual(agg["rep_mae"], 1.0, places=4)
        self.assertAlmostEqual(agg["supported_only"]["rep_mae"], 0.0, places=4)
        self.assertAlmostEqual(agg["supported_only"]["timing_f1"], 1.0, places=4)
        self.assertEqual(agg["masked_false_positives"]["on_occluded"], 1)
        self.assertEqual(agg["masked_false_positives"]["total"], 1)

    def test_f03_counter_cv_tracks_planned_completed_and_skipped_folds(self):
        catalog = {
            "WOD-F03-0": {"session_id": "WOD-F03-0", "day": "2026-12-10", "status": "ready", "title": "D0"},
            "WOD-F03-1": {"session_id": "WOD-F03-1", "day": "2026-12-11", "status": "ready", "title": "D1"},
        }
        b0, r0, pm0 = _write_synthetic_bout(
            self.data, "WOD-F03-0", "b00001", [("Squat", 2.2, 3.7, "accept")],
            duration=6.0, media_offset=0.0, with_acc=False, seed=701,
        )
        b1, r1, pm1 = _write_synthetic_bout(
            self.data, "WOD-F03-1", "b00001",
            [("Squat", 2.2, 3.7, "accept"), ("Squat", 4.0, 5.5, "accept"), ("Squat", 5.8, 7.3, "accept")],
            duration=10.0, media_offset=0.0, with_acc=False, seed=702,
        )
        (self.data / "sessions/WOD-F03-0/bouts.json").write_text(json.dumps({"bouts": [b0]}))
        (self.data / "sessions/WOD-F03-1/bouts.json").write_text(json.dumps({"bouts": [b1]}))
        pose_map = {"WOD-F03-0": {"b00001": pm0}, "WOD-F03-1": {"b00001": pm1}}
        with redirect_stdout(io.StringIO()):
            summary = counter.train_counter(
                r0 + r1, self.data, catalog, pose_map, self.models,
                epochs=2, batch_size=2, device="cpu", min_class_samples=3, export_onnx=False,
            )
        cv = summary["evaluation"]["cross_day_group_kfold"]
        self.assertTrue(cv["evaluated"])
        self.assertEqual(cv["planned_folds"], 2)
        self.assertEqual(cv["folds"], 1)
        self.assertEqual(cv["completed_folds"], 1)
        self.assertEqual(cv["skipped_folds"], 1)
        self.assertEqual(cv["per_day"]["2026-12-10"]["status"], "evaluated")
        self.assertEqual(cv["per_day"]["2026-12-11"]["status"], "skipped")

    def test_e02_rejects_legacy_v2_counter_with_rest_alias_class(self):
        for bad_classes in (["Rest", "휴식"], ["Rest", "rest", "Squat"]):
            meta = {
                "feature_version": counter.COUNTER_PREPROCESS_VERSION,
                "classes": bad_classes,
                "config": {
                    "preprocess_version": counter.COUNTER_PREPROCESS_VERSION,
                    "pose_channels": counter.POSE_FRAME_CHANNELS,
                    "acc_channels": counter.ACC_FRAME_CHANNELS,
                },
            }
            self.assertFalse(counter.is_compatible_model(meta), msg=str(bad_classes))
            self.models.mkdir(parents=True, exist_ok=True)
            (self.models / "counter_reviewed.json").write_text(json.dumps(meta))
            with self.assertRaisesRegex(ValueError, "재학습"):
                counter.load_counter_runtime(self.models, preview=False, use_onnx=False)

    def test_f04_predict_bout_unknown_provenance_and_pending_rest_relabel(self):
        bout, rows, pm = _write_synthetic_bout(
            self.data, "WOD-F04", "b00001",
            [("Squat", 1.5, 3.0, "pending"), ("Squat", 3.5, 5.0, "accept")],
            duration=7.0, media_offset=0.0, with_acc=False, seed=710,
        )
        rows[0]["original_movement"] = "Squat"
        rows[0]["movement"] = "Rest"  # pending Squat relabeled to Rest must still block review_complete!
        rt = {
            "mode": "reviewed",
            "backend": "torch",
            "classes": ["Rest", "Squat"],
            "model": counter.BoutCounterNet(2).eval(),
            "ort_sess": None,
            "meta": {
                "feature_version": counter.COUNTER_PREPROCESS_VERSION,
                "classes": ["Rest", "Squat"],
                "config": {
                    "preprocess_version": counter.COUNTER_PREPROCESS_VERSION,
                    "pose_channels": counter.POSE_FRAME_CHANNELS,
                    "acc_channels": counter.ACC_FRAME_CHANNELS,
                    "min_coverage": 0.2,
                },
            },
        }
        res = counter.predict_bout(bout, self.data, pm["pose_file"], self.models, session_id="WOD-F04", session_rows=rows, runtime=rt)
        self.assertEqual(res["trained_state"], "unknown")
        self.assertEqual(res["pending_reps"], 1)
        self.assertFalse(res["review_complete"])

    def test_fast_cyclic_density_quantile_fallback_and_safety_invariants(self):
        fps = counter.TARGET_FPS
        t_grid = np.arange(0.0, 14.0, 1.0 / fps, dtype=np.float32)
        T = len(t_grid)
        classes = ["Rest", "Double-under", "Wallball Shot"]

        def _make_logits(cls_idx: int, active_mask: np.ndarray, peak_val: float, dens_total: float):
            cls_logits = np.full((3, T), -4.0, dtype=np.float32)
            cls_logits[0, :] = 4.0
            cls_logits[0, active_mask] = -4.0
            cls_logits[cls_idx, active_mask] = 4.0
            peak_logits = np.full((T,), peak_val, dtype=np.float32)
            density = np.zeros((T,), dtype=np.float32)
            n_act = int(active_mask.sum())
            if n_act > 0:
                density[active_mask] = float(dens_total) / float(n_act)
            return cls_logits, peak_logits, density

        # 1. Fast-cyclic plateau recovery (Double-under, ref_dur=0.57s, peak_p≈0.62, dens≈22.4).
        active = (t_grid >= 0.5) & (t_grid <= 13.5)
        cl, pl, dn = _make_logits(1, active, peak_val=0.49, dens_total=22.4)
        present = np.ones((T,), dtype=np.float32)
        dec_fast = counter.decode_bout_predictions(
            cl, pl, dn, t_grid, present, classes, {"Double-under": 0.57, "Wallball Shot": 1.8},
        )
        self.assertEqual(dec_fast["total_reps"], 22)
        self.assertEqual(len(dec_fast["segments"]), 1)
        seg_times = dec_fast["segments"][0]["rep_times"]
        self.assertEqual(len(seg_times), 22)
        self.assertTrue(all(0.5 - 1e-3 <= rt <= 13.5 + 1e-3 for rt in seg_times))
        # Evaluate against 22 evenly spaced true reps inside [0.5, 13.5].
        edges = np.linspace(0.5, 13.5, 23)
        true_reps = [
            dict(movement="Double-under", decision="accept", local_start_sec=float(edges[i]), local_end_sec=float(edges[i + 1]))
            for i in range(22)
        ]
        ev = counter.evaluate_bout_prediction(
            dec_fast, true_reps, np.ones((T,), dtype=np.int64), np.ones((T,), dtype=np.int64),
            active.astype(np.float32), classes, {"Double-under": 0.57},
        )
        self.assertEqual(ev["abs_err"], 0)
        self.assertGreaterEqual(ev["timing_hits"], 20)

        # 2. Anti-FP peak-energy guard: low peak logits suppress density-quantile fallback.
        cl_lowp, pl_lowp, dn_lowp = _make_logits(1, active, peak_val=-4.0, dens_total=10.0)
        dec_lowp = counter.decode_bout_predictions(
            cl_lowp, pl_lowp, dn_lowp, t_grid, present, classes, {"Double-under": 0.57},
        )
        self.assertEqual(dec_lowp["total_reps"], 0)

        # 3. Slow movement unchanged (Wallball Shot, ref_dur=1.8s >= 1.0s): stays on peak decoding (1 peak).
        cl_slow, pl_slow, dn_slow = _make_logits(2, active, peak_val=0.49, dens_total=10.0)
        dec_slow = counter.decode_bout_predictions(
            cl_slow, pl_slow, dn_slow, t_grid, present, classes, {"Wallball Shot": 1.8},
        )
        self.assertEqual(dec_slow["total_reps"], 1)

        # 4. E10 occluded gap invariant: zero rep_times inside occluded [4.0, 6.0], fully occluded -> 0 reps.
        pres_gap = present.copy()
        pres_gap[(t_grid >= 4.0) & (t_grid <= 6.0)] = 0.0
        dec_gap = counter.decode_bout_predictions(
            cl, pl, dn, t_grid, pres_gap, classes, {"Double-under": 0.57},
        )
        self.assertGreater(dec_gap["total_reps"], 0)
        gap_times = dec_gap["segments"][0]["rep_times"]
        self.assertTrue(all(rt < 4.0 - 1e-6 or rt > 6.0 + 1e-6 for rt in gap_times))
        dec_zero = counter.decode_bout_predictions(
            cl, pl, dn, t_grid, np.zeros((T,), dtype=np.float32), classes, {"Double-under": 0.57},
        )
        self.assertEqual(dec_zero["total_reps"], 0)

        # 5. N02 split bout ownership invariant: [0, 6.0) and [6.0, 14.0] do not double-count.
        d_b1 = counter.decode_bout_predictions(
            cl, pl, dn, t_grid, present, classes, {"Double-under": 0.57},
            owner_local_start=0.0, owner_local_end=6.0, end_inclusive=False,
        )
        d_b2 = counter.decode_bout_predictions(
            cl, pl, dn, t_grid, present, classes, {"Double-under": 0.57},
            owner_local_start=6.0, owner_local_end=14.0, end_inclusive=True,
        )
        self.assertTrue(all(rt < 6.0 for seg in d_b1["segments"] for rt in seg["rep_times"]))
        self.assertTrue(all(rt >= 6.0 for seg in d_b2["segments"] for rt in seg["rep_times"]))
        combined_dens = d_b1["density_total_reps"] + d_b2["density_total_reps"]
        self.assertAlmostEqual(combined_dens, 22.4, places=1)
        self.assertLessEqual(abs((d_b1["total_reps"] + d_b2["total_reps"]) - round(combined_dens)), 1)

        # 6. Clear distinct peaks (len(peak_idxs) >= 0.65 * dens_sum) preserve exact peak timestamps.
        pl_sharp = np.full((T,), -5.0, dtype=np.float32)
        expected_times = [2.0, 4.0, 6.0, 8.0]
        for center in expected_times:
            idx = int(round(center * fps))
            pl_sharp[max(0, idx - 1):min(T, idx + 2)] = 4.0
        dn_sharp = np.zeros((T,), dtype=np.float32)
        for center in expected_times:
            dn_sharp[int(round(center * fps))] = 1.25  # dens_sum=5.0, 4 peaks >= 0.65*5.0=3.25
        dec_sharp = counter.decode_bout_predictions(
            cl, pl_sharp, dn_sharp, t_grid, present, classes, {"Double-under": 0.57},
        )
        self.assertEqual(dec_sharp["total_reps"], 4)
        for got, exp in zip(dec_sharp["segments"][0]["rep_times"], expected_times):
            self.assertAlmostEqual(got, exp, delta=1.0 / fps + 1e-3)
