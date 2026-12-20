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
