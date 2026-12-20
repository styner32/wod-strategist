import io
import json
import tempfile
import unittest
from contextlib import redirect_stdout
from pathlib import Path
from unittest.mock import patch

try:
    import numpy as np
    import onnxruntime  # noqa: F401
    import scipy  # noqa: F401
    import sklearn  # noqa: F401
    import torch  # noqa: F401
    import counter
    import run
    import shadow
    import temporal

    from test_counter import _write_synthetic_bout
    from test_temporal import _write_synthetic_sample

    HAS_SHADOW_DEPS = True
except ImportError:
    HAS_SHADOW_DEPS = False


@unittest.skipUnless(HAS_SHADOW_DEPS, "ML shadow deps required (run with train/.venv/bin/python)")
class ShadowEvalTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.data = Path(tmp.name)
        self.models = self.data / "models"
        (self.data / "sessions").mkdir(parents=True, exist_ok=True)

    def test_shadow_eval_separates_unseen_calibrates_thresholds_and_is_read_only(self):
        catalog = {}
        clip_rows = []
        pose_by_id = {}
        bout_poses_by_sid = {}
        seed = 1

        # 2 training days with Squat / Deadlift / Rest clips and bouts.
        for d_idx, day in enumerate(("2026-12-10", "2026-12-11")):
            sid = f"WOD-SH-{d_idx}"
            catalog[sid] = {"session_id": sid, "day": day, "status": "ready", "title": f"Day{d_idx}", "sort": d_idx + 1}
            for mov in ("Squat", "Deadlift", "Rest"):
                for k in range(3):
                    rid = f"{sid}_{mov}_{k}"
                    r, pm = _write_synthetic_sample(self.data, sid, day, rid, mov, with_acc=True, seed=seed)
                    seed += 1
                    r["original_movement"] = mov
                    r["relabeled"] = False
                    r["sample_kind"] = "rest" if mov == "Rest" else "rep"
                    if mov == "Rest":
                        r["rest_source"] = "observed_rest"
                    clip_rows.append(r)
                    pose_by_id[rid] = pm

            bout, b_rows, b_pm = _write_synthetic_bout(
                self.data, sid, "b00001",
                [("Squat", 1.5, 3.0, "accept"), ("Squat", 3.5, 5.0, "accept"), ("Deadlift", 6.0, 7.6, "accept")],
                duration=9.0, media_offset=10.0, with_acc=True, seed=seed,
            )
            seed += 1
            (self.data / "sessions" / sid / "bouts.json").write_text(json.dumps({"bouts": [bout]}))
            bout_poses_by_sid[sid] = {"b00001": b_pm}
            for br in b_rows:
                br["day"] = day
                br["original_movement"] = br["movement"]
            clip_rows.extend(b_rows)

        with redirect_stdout(io.StringIO()):
            temporal.train_temporal(
                [r for r in clip_rows if r["id"] in pose_by_id],
                self.data, pose_by_id, self.models,
                epochs=4, batch_size=6, lr=3e-3, device="cpu",
                min_class_samples=3, seed=42, export_onnx=True,
            )
            counter.train_counter(
                [r for r in clip_rows if r["id"] not in pose_by_id],
                self.data, catalog, bout_poses_by_sid, self.models,
                epochs=3, batch_size=2, lr=2e-3, device="cpu",
                min_class_samples=3, seed=42, export_onnx=True,
            )

        # Add a 3rd unseen session with accepted, relabeled, rejected, and pending clips + bout with confirmed records.
        u_sid = "WOD-SH-2"
        u_day = "2026-12-12"
        catalog[u_sid] = {"session_id": u_sid, "day": u_day, "status": "ready", "title": "Unseen", "sort": 3}

        r_ok, pm_ok = _write_synthetic_sample(self.data, u_sid, u_day, "u_ok", "Squat", with_acc=True, seed=50)
        r_ok.update(original_movement="Squat", relabeled=False, decision="accept", sample_kind="rep")

        r_rel, pm_rel = _write_synthetic_sample(self.data, u_sid, u_day, "u_rel", "Deadlift", with_acc=True, seed=51)
        r_rel.update(original_movement="Squat", relabeled=True, decision="accept", sample_kind="rep")

        r_rej, pm_rej = _write_synthetic_sample(self.data, u_sid, u_day, "u_rej", "Squat", with_acc=True, seed=52)
        r_rej.update(original_movement="Squat", relabeled=False, decision="reject", sample_kind="rep")

        r_pend, pm_pend = _write_synthetic_sample(self.data, u_sid, u_day, "u_pend", "Squat", with_acc=True, seed=53)
        r_pend.update(original_movement="Squat", relabeled=False, decision="pending", sample_kind="rep")

        for r, pm in ((r_ok, pm_ok), (r_rel, pm_rel), (r_rej, pm_rej), (r_pend, pm_pend)):
            clip_rows.append(r)
            pose_by_id[r["id"]] = pm

        u_bout, u_brows, u_bpm = _write_synthetic_bout(
            self.data, u_sid, "b00001",
            [("Squat", 1.5, 3.0, "accept"), ("Squat", 3.5, 5.0, "accept"), ("Squat", 6.0, 7.5, "reject")],
            duration=9.0, media_offset=10.0, with_acc=True, seed=54,
        )
        # Exact-contained confirmed record (2 reps) and partially overlapping record (10 reps, must be excluded).
        u_bout["confirmed_records"] = [
            {"id": 1, "movement": "Squat", "outcome": "completed", "reps": 2, "start_sec": 12.0, "end_sec": 17.0},
            {"id": 2, "movement": "Squat", "outcome": "completed", "reps": 10, "start_sec": 5.0, "end_sec": 25.0},
        ]
        (self.data / "sessions" / u_sid / "bouts.json").write_text(json.dumps({"bouts": [u_bout]}))
        bout_poses_by_sid[u_sid] = {"b00001": u_bpm}
        for br in u_brows:
            br["day"] = u_day
            br["original_movement"] = br["movement"]
        clip_rows.extend(u_brows)

        # Snapshot files inside data_dir before shadow evaluation.
        before_files = sorted(str(p.relative_to(self.data)) for p in self.data.rglob("*") if p.is_file())
        out_tmp = tempfile.TemporaryDirectory()
        self.addCleanup(out_tmp.cleanup)
        out_json = Path(out_tmp.name) / "shadow_report.json"

        report = shadow.evaluate_shadow(
            clip_rows, self.data, catalog, pose_by_id, bout_poses_by_sid, self.models,
            use_onnx=True, out_path=out_json,
        )
        after_files = sorted(str(p.relative_to(self.data)) for p in self.data.rglob("*") if p.is_file())
        # Strictly read-only inside data_dir (no temporal_predictions.json created).
        self.assertEqual(before_files, after_files)
        self.assertFalse((self.models / "temporal_predictions.json").exists())
        self.assertTrue(out_json.is_file())
        loaded_out = json.loads(out_json.read_text(encoding="utf-8"))
        self.assertEqual(loaded_out["mode"], "reviewed")
        self.assertEqual(loaded_out["backend"], "onnx")

        temp = report["temporal"]
        self.assertEqual(temp["unseen_count"], 3)
        self.assertEqual(temp["trained_count"], 18)
        self.assertEqual(temp["skipped_pending"], 1)
        u_gem = temp["unseen"]["gemini"]
        self.assertEqual(u_gem["total_candidates"], 3)
        self.assertEqual(u_gem["gemini_exact_accept"], 1)
        self.assertEqual(u_gem["human_relabeled"], 1)
        self.assertEqual(u_gem["human_rejected"], 1)
        self.assertEqual(temp["unseen"]["local"]["relabel_total"], 1)
        self.assertEqual(temp["unseen"]["reject_trap"]["rejected_total"], 1)

        # Coverage is monotonically non-increasing across thresholds 0.70..0.95.
        covs = [row["coverage"] for row in temp["unseen"]["calibration"]]
        self.assertEqual(len(covs), 5)
        for a, b in zip(covs, covs[1:]):
            self.assertGreaterEqual(a, b)

        cnt = report["counter"]
        self.assertEqual(cnt["untrained"]["bout_count"], 1)
        self.assertEqual(cnt["trained"]["bout_count"], 2)
        self.assertEqual(cnt["untrained"]["human_accepted_total_reps"], 2)
        self.assertEqual(cnt["untrained"]["gemini_raw_total_reps"], 3)
        unseen_sess = next(s for s in cnt["sessions"] if s["session_id"] == u_sid)
        self.assertEqual(unseen_sess["web_confirmed_reps"], 2)
        self.assertEqual(unseen_sess["excluded_partial_confirmed"], 1)

        text = shadow.format_shadow_report(report)
        self.assertIn("오프라인 Shadow 비교", text)
        self.assertIn("신뢰도 임계값 캘리브레이션", text)
        self.assertIn("동작별 준비 상태", text)
        self.assertIn("연속 구간 카운터", text)

        # Verify run.py CLI delegation stays read-only and returns 0.
        data_root = self.data / "1"
        cli_sid = "WOD-20261212-01MA0P15V39ZXAA3GC6M2W88WH"
        (data_root / "sessions" / cli_sid).mkdir(parents=True, exist_ok=True)
        run.write(data_root / "sessions" / cli_sid / "rows.json", [
            {"id": "cli_r1", "movement": "Squat", "session_id": cli_sid, "day": "2026-12-12", "start_sec": 0.0, "end_sec": 1.0, "seconds": 1.0}
        ])
        run.write(data_root / "catalog.json", {
            cli_sid: {
                "session_id": cli_sid,
                "day": "2026-12-12", "status": "ready", "title": "Test", "sort": 1, "count": 1, "note": "", "source": "history",
            }
        })
        fake_report = {"version": 1, "mode": "reviewed", "backend": "onnx", "session_filter": "", "temporal": None, "counter": None}
        buf = io.StringIO()
        with (
            patch.object(run, "DATA", self.data),
            patch.object(shadow, "evaluate_shadow", return_value=fake_report) as mock_eval,
            patch("sys.argv", ["run.py", "shadow-eval", "--use-onnx"]),
            redirect_stdout(buf),
        ):
            rc = run.main()
        self.assertEqual(rc, 0)
        mock_eval.assert_called_once()
        self.assertIn("오프라인 Shadow 비교", buf.getvalue())

    def test_e08_readiness_requires_independent_evidence_and_handles_missing_provenance(self):
        rows = []
        pose_by_id = {}
        seed = 100
        for d_idx, day in enumerate(("2026-12-10", "2026-12-11")):
            for k in range(10):
                rid = f"t_{d_idx}_{k}"
                r, pm = _write_synthetic_sample(self.data, f"s{d_idx}", day, rid, "Squat", with_acc=False, seed=seed)
                seed += 1
                r.update(original_movement="Squat", relabeled=False, decision="accept", sample_kind="rep")
                rows.append(r)
                pose_by_id[rid] = pm
        # Add 5 extra unseen Squat clips + 5 unseen Deadlift clips on day 3.
        unseen_squats = []
        for k in range(5):
            rid = f"u_sq_{k}"
            r, pm = _write_synthetic_sample(self.data, "s2", "2026-12-12", rid, "Squat", with_acc=False, seed=seed)
            seed += 1
            r.update(original_movement="Squat", relabeled=False, decision="accept", sample_kind="rep")
            unseen_squats.append(r)
            pose_by_id[rid] = pm
        unseen_deads = []
        for k in range(5):
            rid = f"u_dl_{k}"
            r, pm = _write_synthetic_sample(self.data, "s2", "2026-12-12", rid, "Deadlift", with_acc=False, seed=seed)
            seed += 1
            r.update(original_movement="Deadlift", relabeled=False, decision="accept", sample_kind="rep")
            unseen_deads.append(r)
            pose_by_id[rid] = pm

        class _AlwaysSquat:
            def run(self, _out, feed):
                n = feed["x_pose"].shape[0]
                logits = np.full((n, 3), -4.0, dtype=np.float32)
                logits[:, 2] = 4.0  # ~99.9% confidence Squat
                return [logits]

        class _PerfectByFlag:
            def __init__(self, labels):
                self._labels = list(labels)
                self._idx = 0

            def run(self, _out, feed):
                n = feed["x_pose"].shape[0]
                logits = np.full((n, 3), -4.0, dtype=np.float32)
                for i in range(n):
                    lbl = self._labels[self._idx + i]
                    logits[i, 1 if lbl == "Deadlift" else 2] = 4.0
                self._idx += n
                return [logits]

        trained_ids = [r["id"] for r in rows]
        trained_sessions = {
            "s0": {"day": "2026-12-10", "count": 10},
            "s1": {"day": "2026-12-11", "count": 10},
        }

        def _run(eval_rows, trained_list, cv_doc, *, sess_map=trained_sessions, sess_model=None):
            rt = {
                "mode": "reviewed",
                "backend": "onnx",
                "classes": ["Rest", "Deadlift", "Squat"],
                "ort_sess": sess_model if sess_model is not None else _AlwaysSquat(),
                "model": None,
                "meta": {
                    "trained_sample_ids": trained_list,
                    "trained_sessions": sess_map,
                    "evaluation": {"cross_day_group_kfold": cv_doc},
                    "config": {"min_coverage": 0.2},
                },
            }
            return shadow._evaluate_temporal_shadow(eval_rows, self.data, pose_by_id, rt)

        def _by_mov(rep, name):
            return next(m for m in rep["per_movement"] if m["movement"] == name)

        # Case 1: 20 trained only, CV not evaluated -> watch (NOT ready!), scope=in_sample.
        r1 = _run(rows, trained_ids, {"evaluated": False})
        m1 = _by_mov(r1, "Squat")
        self.assertEqual(m1["shadow_scope"], "in_sample")
        self.assertEqual(m1["readiness"], "watch")

        # Case 2: 20 trained + 2 unseen -> still watch (< 5 unseen_day and no valid CV).
        r2 = _run(rows + unseen_squats[:2], trained_ids, {"evaluated": False})
        self.assertEqual(_by_mov(r2, "Squat")["readiness"], "watch")

        # Case 3: 20 trained + 5 unseen_day Squats only (no negative comparison clips) -> watch!
        r3 = _run(rows + unseen_squats, trained_ids, {"evaluated": False})
        m3 = _by_mov(r3, "Squat")
        self.assertEqual(m3["shadow_scope"], "unseen_day")
        self.assertEqual(m3["neg_n"], 0)
        self.assertEqual(m3["readiness"], "watch")
        self.assertIn("대조 표본 부족", m3["readiness_reason"])

        # Case 4: missing trained_sample_ids provenance even with CV F1=0.99 -> NOT ready!
        r4 = _run(
            rows + unseen_squats + unseen_deads,
            [],
            {"evaluated": True, "exercise_scored": 20, "macro_f1": 0.99, "per_class": {"Squat": {"f1": 0.99}}},
            sess_map={},
        )
        self.assertFalse(r4["provenance_known"])
        self.assertEqual(_by_mov(r4, "Squat")["readiness"], "watch")
        self.assertIn("이력 미확인", _by_mov(r4, "Squat")["readiness_reason"])

        # Case 5: legacy CV without exercise_scored -> cv_valid=False, NOT ready.
        r5 = _run(rows, trained_ids, {"evaluated": True, "macro_f1": 1.0, "per_class": {"Squat": {"f1": 1.0}}})
        self.assertFalse(r5["cv_valid"])
        self.assertEqual(_by_mov(r5, "Squat")["readiness"], "watch")

        # Case 6 (normal discriminative control): 5 unseen Squat + 5 unseen Deadlift accurately predicted -> ready!
        ctrl_rows = rows + unseen_squats + unseen_deads
        ctrl_labels = [r["movement"] for r in ctrl_rows]
        r6 = _run(ctrl_rows, trained_ids, {"evaluated": False}, sess_model=_PerfectByFlag(ctrl_labels))
        m6 = _by_mov(r6, "Squat")
        self.assertEqual(m6["shadow_scope"], "unseen_day")
        self.assertEqual(m6["precision_85"], 1.0)
        self.assertEqual(m6["recall_85"], 1.0)
        self.assertEqual(m6["f1_85"], 1.0)
        self.assertEqual(m6["fp_85"], 0)
        self.assertEqual(m6["readiness"], "ready")

    def test_e08_repro_a_pose_less_day2_row_does_not_promote_readiness(self):
        rows = []
        pose_by_id = {}
        seed = 400
        # Day 1 session sA: 14 trained Squat + 3 trained Deadlift + 5 same-day unseen Squat (all posed).
        trained_ids = []
        for k in range(14):
            rid = f"a_tr_sq_{k}"
            r, pm = _write_synthetic_sample(self.data, "sA", "2026-12-10", rid, "Squat", with_acc=False, seed=seed)
            seed += 1
            r.update(original_movement="Squat", relabeled=False, decision="accept", sample_kind="rep")
            rows.append(r)
            pose_by_id[rid] = pm
            trained_ids.append(rid)
        for k in range(3):
            rid = f"a_tr_dl_{k}"
            r, pm = _write_synthetic_sample(self.data, "sA", "2026-12-10", rid, "Deadlift", with_acc=False, seed=seed)
            seed += 1
            r.update(original_movement="Deadlift", relabeled=False, decision="accept", sample_kind="rep")
            rows.append(r)
            pose_by_id[rid] = pm
            trained_ids.append(rid)
        for k in range(5):
            rid = f"a_u_sq_{k}"
            r, pm = _write_synthetic_sample(self.data, "sA", "2026-12-10", rid, "Squat", with_acc=False, seed=seed)
            seed += 1
            r.update(original_movement="Squat", relabeled=False, decision="accept", sample_kind="rep")
            rows.append(r)
            pose_by_id[rid] = pm

        # Day 2 session sB: 1 pose-less Squat row (excluded from evaluation).
        nopose_row = {
            "id": "b_nopose_sq", "session_id": "sB", "day": "2026-12-11",
            "movement": "Squat", "original_movement": "Squat",
            "relabeled": False, "decision": "accept", "sample_kind": "rep", "acc_file": "",
        }
        rows.append(nopose_row)

        class _AlwaysSquat:
            def run(self, _out, feed):
                n = feed["x_pose"].shape[0]
                logits = np.full((n, 3), -4.0, dtype=np.float32)
                logits[:, 2] = 4.0
                return [logits]

        rt = {
            "mode": "reviewed",
            "backend": "onnx",
            "classes": ["Rest", "Deadlift", "Squat"],
            "ort_sess": _AlwaysSquat(),
            "model": None,
            "meta": {
                "trained_sample_ids": trained_ids,
                "trained_sessions": {"sA": {"day": "2026-12-10", "count": 17}},
                "evaluation": {"cross_day_group_kfold": {"evaluated": False}},
                "config": {"min_coverage": 0.2},
            },
        }
        rep = shadow._evaluate_temporal_shadow(rows, self.data, pose_by_id, rt)
        sq = next(m for m in rep["per_movement"] if m["movement"] == "Squat")
        self.assertEqual(sq["collected_days"], 2)
        self.assertEqual(sq["collected_samples"], 20)
        self.assertEqual(sq["eval_days"], 1)
        self.assertEqual(sq["eval_samples"], 19)
        self.assertEqual(sq["unseen_n"], 5)
        self.assertEqual(sq["unseen_day_n"], 0)
        self.assertEqual(sq["shadow_scope"], "unseen_same_day")
        self.assertEqual(sq["readiness"], "needs_data")

    def test_e08_repro_b_false_positives_block_ready_even_with_100pct_recall(self):
        rows = []
        pose_by_id = {}
        seed = 500
        trained_ids = []
        for k in range(15):
            rid = f"b_tr_sq_{k}"
            r, pm = _write_synthetic_sample(self.data, "s1", "2026-12-10", rid, "Squat", with_acc=False, seed=seed)
            seed += 1
            r.update(original_movement="Squat", relabeled=False, decision="accept", sample_kind="rep")
            rows.append(r)
            pose_by_id[rid] = pm
            trained_ids.append(rid)
        for k in range(5):
            rid = f"b_u_sq_{k}"
            r, pm = _write_synthetic_sample(self.data, "s2", "2026-12-11", rid, "Squat", with_acc=False, seed=seed)
            seed += 1
            r.update(original_movement="Squat", relabeled=False, decision="accept", sample_kind="rep")
            rows.append(r)
            pose_by_id[rid] = pm
        for k in range(95):
            rid = f"b_u_dl_{k}"
            r, pm = _write_synthetic_sample(self.data, "s2", "2026-12-11", rid, "Deadlift", with_acc=False, seed=seed)
            seed += 1
            r.update(original_movement="Deadlift", relabeled=False, decision="accept", sample_kind="rep")
            rows.append(r)
            pose_by_id[rid] = pm

        class _AlwaysSquat:
            def run(self, _out, feed):
                n = feed["x_pose"].shape[0]
                logits = np.full((n, 3), -4.0, dtype=np.float32)
                logits[:, 2] = 4.0
                return [logits]

        rt = {
            "mode": "reviewed",
            "backend": "onnx",
            "classes": ["Rest", "Deadlift", "Squat"],
            "ort_sess": _AlwaysSquat(),
            "model": None,
            "meta": {
                "trained_sample_ids": trained_ids,
                "trained_sessions": {"s1": {"day": "2026-12-10", "count": 15}},
                "evaluation": {"cross_day_group_kfold": {"evaluated": False}},
                "config": {"min_coverage": 0.2},
            },
        }
        rep = shadow._evaluate_temporal_shadow(rows, self.data, pose_by_id, rt)
        sq = next(m for m in rep["per_movement"] if m["movement"] == "Squat")
        self.assertEqual(sq["unseen_day_n"], 5)
        self.assertEqual(sq["neg_n"], 95)
        self.assertEqual(sq["fp_85"], 95)
        self.assertAlmostEqual(sq["precision_85"], 0.05, places=4)
        self.assertAlmostEqual(sq["recall_85"], 1.0, places=4)
        self.assertAlmostEqual(sq["f1_85"], 0.0952, places=4)
        self.assertEqual(sq["readiness"], "watch")
        self.assertIn("오탐 과다", sq["readiness_reason"])
        txt = shadow.format_shadow_report({
            "mode": "reviewed", "backend": "onnx", "session_filter": "",
            "temporal": rep, "counter": None,
        })
        self.assertIn("P 5.0%", txt)
        self.assertIn("FP 95", txt)

    def test_e09_original_movement_used_for_gemini_candidates_both_directions(self):
        # 1) Original Squat accepted, 2) Original Squat relabeled to Rest & accepted,
        # 3) Original Rest relabeled to Squat & accepted.
        r1, p1 = _write_synthetic_sample(self.data, "s_e09", "2026-12-12", "e1", "Squat", with_acc=False, seed=301)
        r1.update(original_movement="Squat", relabeled=False, decision="accept", sample_kind="rep")
        r2, p2 = _write_synthetic_sample(self.data, "s_e09", "2026-12-12", "e2", "Rest", with_acc=False, seed=302)
        r2.update(original_movement="Squat", relabeled=True, decision="accept", sample_kind="rest")
        r3, p3 = _write_synthetic_sample(self.data, "s_e09", "2026-12-12", "e3", "Squat", with_acc=False, seed=303)
        r3.update(original_movement="Rest", relabeled=True, decision="accept", sample_kind="rep")
        rows = [r1, r2, r3]
        poses = {"e1": p1, "e2": p2, "e3": p3}

        class _AlwaysSquat:
            def run(self, _out, feed):
                n = feed["x_pose"].shape[0]
                logits = np.full((n, 2), -4.0, dtype=np.float32)
                logits[:, 1] = 4.0
                return [logits]

        rt = {
            "mode": "reviewed",
            "backend": "onnx",
            "classes": ["Rest", "Squat"],
            "ort_sess": _AlwaysSquat(),
            "model": None,
            "meta": {"trained_sample_ids": ["other"], "evaluation": {}, "config": {"min_coverage": 0.2}},
        }
        res = shadow._evaluate_temporal_shadow(rows, self.data, poses, rt)
        gem = res["unseen"]["gemini"]
        self.assertEqual(gem["total_candidates"], 2)     # only e1 and e2 were original Gemini exercise candidates
        self.assertEqual(gem["gemini_exact_accept"], 1)  # e1
        self.assertEqual(gem["human_relabeled"], 1)      # e2 (Squat -> Rest)
        self.assertAlmostEqual(gem["gemini_precision"], 0.5, places=4)
        loc = res["unseen"]["local"]
        self.assertEqual(loc["supported_accepted"], 3)
        self.assertEqual(loc["relabel_total"], 2)        # e2 and e3

        # Counter gemini_raw_reps retains Squat->Rest relabeled candidate.
        bout, b_rows, b_pm = _write_synthetic_bout(
            self.data, "WOD-E09", "b00001",
            [("Squat", 1.5, 3.0, "accept"), ("Squat", 3.5, 5.0, "accept")],
            duration=8.0, media_offset=10.0, with_acc=False, seed=304,
        )
        b_rows[1]["movement"] = "Rest"
        b_rows[1]["original_movement"] = "Squat"
        (self.data / "sessions/WOD-E09/bouts.json").write_text(json.dumps({"bouts": [bout]}))
        cat = {"WOD-E09": {"session_id": "WOD-E09", "day": "2026-12-12", "status": "ready", "title": "E09"}}
        fake_pred = {
            "total_reps": 1, "accepted_total_reps": 1, "pending_reps": 0,
            "trained_state": "untrained", "confirmed_records": [],
        }
        c_rt = {
            "mode": "reviewed", "backend": "onnx", "classes": ["Rest", "Squat"],
            "meta": {"trained_bout_ids": ["other:b00001"], "evaluation": {}},
        }
        with patch.object(counter, "predict_bout", return_value=fake_pred):
            c_res = shadow._evaluate_counter_shadow(b_rows, self.data, cat, {"WOD-E09": {"b00001": b_pm}}, c_rt)
        self.assertEqual(c_res["untrained"]["gemini_raw_total_reps"], 2)
        self.assertEqual(c_res["untrained"]["human_accepted_total_reps"], 1)

    def test_f04_counter_shadow_handles_missing_provenance_and_skips_pending_rest_relabel(self):
        bout, b_rows, b_pm = _write_synthetic_bout(
            self.data, "WOD-F04-SH", "b00001",
            [("Squat", 1.5, 3.0, "pending"), ("Squat", 3.5, 5.0, "accept")],
            duration=7.0, media_offset=0.0, with_acc=False, seed=601,
        )
        b_rows[0]["original_movement"] = "Squat"
        b_rows[0]["movement"] = "Rest"
        (self.data / "sessions/WOD-F04-SH/bouts.json").write_text(json.dumps({"bouts": [bout]}))
        cat = {"WOD-F04-SH": {"session_id": "WOD-F04-SH", "day": "2026-12-12", "status": "ready", "title": "F04"}}
        c_rt = {
            "mode": "reviewed",
            "backend": "torch",
            "classes": ["Rest", "Squat"],
            "model": counter.BoutCounterNet(2).eval(),
            "ort_sess": None,
            "meta": {
                "feature_version": counter.COUNTER_PREPROCESS_VERSION,
                "classes": ["Rest", "Squat"],
                "evaluation": {},
                "config": {
                    "preprocess_version": counter.COUNTER_PREPROCESS_VERSION,
                    "pose_channels": counter.POSE_FRAME_CHANNELS,
                    "acc_channels": counter.ACC_FRAME_CHANNELS,
                    "min_coverage": 0.2,
                },
            },
        }
        # Pending Squat relabeled to Rest blocks bout evaluation.
        c_res_pend = shadow._evaluate_counter_shadow(b_rows, self.data, cat, {"WOD-F04-SH": {"b00001": b_pm}}, c_rt)
        self.assertFalse(c_res_pend["provenance_known"])
        self.assertEqual(c_res_pend["skipped_pending_bouts"], 1)
        self.assertEqual(c_res_pend["untrained"]["bout_count"], 0)

        # Once reviewed, missing trained_bout_ids keeps provenance_known=False and untrained=0.
        b_rows[0]["decision"] = "accept"
        c_res_unk = shadow._evaluate_counter_shadow(b_rows, self.data, cat, {"WOD-F04-SH": {"b00001": b_pm}}, c_rt)
        self.assertFalse(c_res_unk["provenance_known"])
        self.assertEqual(c_res_unk["all"]["bout_count"], 1)
        self.assertEqual(c_res_unk["untrained"]["bout_count"], 0)
        txt = shadow.format_shadow_report({"mode": "reviewed", "backend": "torch", "session_filter": "", "temporal": None, "counter": c_res_unk})
        self.assertIn("trained_bout_ids", txt)
        self.assertIn("이력미확인 전체", txt)

        # E02: legacy v2 counter model with rest alias returns None in shadow loader.
        self.models.mkdir(parents=True, exist_ok=True)
        (self.models / "counter_reviewed.json").write_text(json.dumps({
            "feature_version": counter.COUNTER_PREPROCESS_VERSION,
            "classes": ["Rest", "휴식"],
            "config": {
                "preprocess_version": counter.COUNTER_PREPROCESS_VERSION,
                "pose_channels": counter.POSE_FRAME_CHANNELS,
                "acc_channels": counter.ACC_FRAME_CHANNELS,
            },
        }))
        self.assertIsNone(shadow._load_counter_runtime_optional(self.models, preview=False, use_onnx=False))
