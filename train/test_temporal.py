import io
import json
import tempfile
import unittest
from contextlib import redirect_stdout
from pathlib import Path

try:
    import numpy as np
    import onnxruntime  # noqa: F401
    import sklearn  # noqa: F401
    import torch  # noqa: F401
    import temporal

    HAS_TEMPORAL_DEPS = True
except ImportError:
    HAS_TEMPORAL_DEPS = False


def _write_synthetic_sample(data_dir: Path, sid: str, day: str, rid: str, movement: str, *, with_acc: bool, seed: int):
    rng = np.random.default_rng(seed)
    sess_dir = data_dir / "sessions" / sid
    (sess_dir / "poses").mkdir(parents=True, exist_ok=True)
    (sess_dir / "acc").mkdir(parents=True, exist_ok=True)

    T = 40
    times = np.linspace(0.0, 2.0, T, dtype=np.float32)
    phase = np.linspace(0.0, 2.0 * np.pi, T, dtype=np.float32)
    kp_rel = np.zeros((T, 17, 3), dtype=np.float32)
    kp_rel[:, :, 2] = 0.9
    if movement == "Squat":
        # Vertical oscillation on hips/knees/shoulders.
        osc = np.sin(phase)
        kp_rel[:, 5, 1] = -1.0 + 0.5 * osc
        kp_rel[:, 6, 1] = -1.0 + 0.5 * osc
        kp_rel[:, 11, 1] = 0.0 + 0.4 * osc
        kp_rel[:, 12, 1] = 0.0 + 0.4 * osc
        kp_rel[:, 13, 0] = -0.3 - 0.3 * osc
        kp_rel[:, 14, 0] = 0.3 + 0.3 * osc
        acc_sig = np.stack([np.zeros(100), np.sin(np.linspace(0, 2 * np.pi, 100)), np.ones(100) * 0.8], axis=1)
    elif movement == "Deadlift":
        # Horizontal torso hinge.
        osc = np.cos(phase)
        kp_rel[:, 5, 0] = 0.8 * osc
        kp_rel[:, 6, 0] = 0.8 * osc
        kp_rel[:, 9, 1] = 0.7 + 0.6 * osc
        kp_rel[:, 10, 1] = 0.7 + 0.6 * osc
        acc_sig = np.stack([np.cos(np.linspace(0, 2 * np.pi, 100)), np.zeros(100), np.ones(100) * -0.5], axis=1)
    else:
        # Static Rest pose.
        kp_rel[:, 5, 1] = -0.9
        kp_rel[:, 6, 1] = -0.9
        acc_sig = np.stack([np.zeros(100), np.ones(100) * 0.98, np.zeros(100)], axis=1)

    kp_rel[:, :, :2] += rng.normal(0.0, 0.02, size=(T, 17, 2)).astype(np.float32)
    present = np.ones((T,), dtype=bool)
    pose_rel = f"sessions/{sid}/poses/{rid}.npz"
    np.savez_compressed(
        data_dir / pose_rel,
        keypoints_rel=kp_rel,
        target_present=present,
        frame_times=times,
        core_offset_start=np.float32(0.2),
        core_offset_end=np.float32(1.8),
        target_coverage=np.float32(1.0),
    )

    acc_rel = ""
    if with_acc:
        acc_rel = f"sessions/{sid}/acc/{rid}.json"
        acc_t = np.linspace(0.0, 2.0, 100, dtype=np.float32)
        acc_sig = acc_sig + rng.normal(0.0, 0.02, size=acc_sig.shape)
        samples = [[round(float(acc_t[i]), 4), round(float(acc_sig[i, 0]), 4),
                    round(float(acc_sig[i, 1]), 4), round(float(acc_sig[i, 2]), 4)] for i in range(100)]
        (data_dir / acc_rel).write_text(json.dumps({"samples": samples}))

    row = dict(
        id=rid, session_id=sid, day=day, movement=movement, decision="accept",
        start_sec=0.2, end_sec=1.8, seconds=1.6, clip_start_sec=0.0, clip_end_sec=2.0,
        core_offset_start=0.2, core_offset_end=1.8, acc_file=acc_rel,
    )
    return row, {"pose_file": pose_rel}


@unittest.skipUnless(HAS_TEMPORAL_DEPS, "ML temporal deps required (run with train/.venv/bin/python)")
class TemporalModelTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.data = Path(tmp.name)
        self.models = self.data / "models"

    def test_load_clip_tensors_with_and_without_acc_and_low_coverage(self):
        row_acc, meta_acc = _write_synthetic_sample(
            self.data, "s1", "2026-12-10", "r1", "Squat", with_acc=True, seed=1,
        )
        t_acc = temporal.load_clip_tensors(row_acc, self.data, meta_acc["pose_file"])
        self.assertEqual(t_acc["x_pose"].shape, (temporal.POSE_CHANNELS, temporal.SEQ_LEN))
        self.assertEqual(t_acc["x_acc"].shape, (temporal.ACC_CHANNELS, temporal.SEQ_LEN))
        self.assertEqual(float(t_acc["has_acc"]), 1.0)
        self.assertEqual(t_acc["x_pose"].dtype, np.float32)

        row_no_acc, meta_no_acc = _write_synthetic_sample(
            self.data, "s1", "2026-12-10", "r2", "Deadlift", with_acc=False, seed=2,
        )
        t_no_acc = temporal.load_clip_tensors(row_no_acc, self.data, meta_no_acc["pose_file"])
        self.assertEqual(float(t_no_acc["has_acc"]), 0.0)
        self.assertTrue(np.all(t_no_acc["x_acc"] == 0.0))

        # Low coverage is rejected.
        low_path = self.data / "sessions/s1/poses/low.npz"
        np.savez_compressed(
            low_path,
            keypoints_rel=np.zeros((10, 17, 3), dtype=np.float32),
            target_present=np.zeros((10,), dtype=bool),
            frame_times=np.linspace(0.0, 1.0, 10, dtype=np.float32),
            target_coverage=np.float32(0.05),
        )
        self.assertIsNone(temporal.load_clip_tensors(row_no_acc, self.data, "sessions/s1/poses/low.npz"))

    def test_augment_sample_horizontal_flip_symmetry(self):
        xp = np.zeros((temporal.POSE_CHANNELS, temporal.SEQ_LEN), dtype=np.float32)
        rel = xp[:51].reshape(17, 3, temporal.SEQ_LEN)
        rel[5, 0, :] = 0.4   # left shoulder x
        rel[5, 2, :] = 0.9
        rel[6, 0, :] = -0.2  # right shoulder x
        rel[6, 2, :] = 0.9
        vel = xp[51:85].reshape(17, 2, temporal.SEQ_LEN)
        vel[5, 0, :] = 0.1
        vel[6, 0, :] = -0.3
        xp[85, :] = 1.0
        xa = np.ones((temporal.ACC_CHANNELS, temporal.SEQ_LEN), dtype=np.float32)

        rng = np.random.default_rng(0)
        out_p, out_a, out_ha = temporal.augment_sample(xp, xa, 1.0, rng, modality_dropout=1.0, flip_prob=1.0)
        out_rel = out_p[:51].reshape(17, 3, temporal.SEQ_LEN)
        out_vel = out_p[51:85].reshape(17, 2, temporal.SEQ_LEN)
        # Left shoulder receives negated right shoulder x, and vice versa.
        np.testing.assert_allclose(out_rel[5, 0, :], 0.2, atol=0.1)
        np.testing.assert_allclose(out_rel[6, 0, :], -0.4, atol=0.1)
        np.testing.assert_allclose(out_vel[5, 0, :], 0.3, atol=1e-5)
        np.testing.assert_allclose(out_vel[6, 0, :], -0.1, atol=1e-5)
        # Full modality dropout clears ACC and flag.
        self.assertEqual(out_ha, 0.0)
        self.assertTrue(np.all(out_a == 0.0))

    def test_train_temporal_eval_onnx_parity_and_predict(self):
        rows, pose_by_id = [], {}
        seed = 10
        for d_idx, day in enumerate(("2026-12-10", "2026-12-11", "2026-12-12")):
            sid = f"WOD-DAY-{d_idx}"
            for mov in ("Squat", "Deadlift", "Rest"):
                for k in range(2):
                    rid = f"d{d_idx}_{mov}_{k}"
                    with_acc = (k == 0)  # mixed sensor availability
                    row, meta = _write_synthetic_sample(
                        self.data, sid, day, rid, mov, with_acc=with_acc, seed=seed,
                    )
                    rows.append(row)
                    pose_by_id[rid] = meta
                    seed += 1
        # Add a rare class (1 sample) that should be skipped from training.
        rare_row, rare_meta = _write_synthetic_sample(
            self.data, "WOD-DAY-2", "2026-12-12", "rare_1", "RareMove", with_acc=False, seed=999,
        )
        rows.append(rare_row)
        pose_by_id["rare_1"] = rare_meta

        with redirect_stdout(io.StringIO()):
            summary = temporal.train_temporal(
                rows, self.data, pose_by_id, self.models,
                epochs=20, batch_size=8, lr=3e-3, device="cpu",
                min_class_samples=3, seed=42, export_onnx=True,
            )

        self.assertEqual(summary["classes"], ["Deadlift", "Rest", "Squat"])
        self.assertEqual(summary["skipped_rare_classes"], {"RareMove": 1})
        self.assertLess(summary["onnx_max_diff"], 1e-3)

        meta_path = Path(summary["path"])
        meta = json.loads(meta_path.read_text())
        self.assertEqual(meta["eval_holdout_day"], "2026-12-12")
        self.assertEqual(len(meta["trained_sample_ids"]), 18)
        self.assertEqual(sorted(meta["trained_sessions"]), ["WOD-DAY-0", "WOD-DAY-1", "WOD-DAY-2"])
        self.assertTrue((self.models / "temporal_reviewed.pt").is_file())
        self.assertTrue((self.models / "temporal_reviewed.onnx").is_file())

        chrono = meta["evaluation"]["latest_day_holdout"]
        cv = meta["evaluation"]["cross_day_group_kfold"]
        self.assertTrue(chrono["evaluated"])
        self.assertTrue(cv["evaluated"])
        self.assertGreaterEqual(cv["accuracy"], 0.75)

        # Verify PyTorch and ONNX Runtime produce matching predictions (both with and without ACC).
        for idx in (0, 1):
            sample = rows[idx]
            p_file = pose_by_id[sample["id"]]["pose_file"]
            pred_pt = temporal.predict_sample(sample, self.data, p_file, self.models, use_onnx=False)
            pred_ox = temporal.predict_sample(sample, self.data, p_file, self.models, use_onnx=True)
            self.assertEqual(pred_pt["predicted"], pred_ox["predicted"])
            self.assertAlmostEqual(pred_pt["confidence"], pred_ox["confidence"], places=3)
            self.assertEqual(pred_pt["has_acc"], idx == 0)
            self.assertEqual(pred_pt["trained_state"], "trained")

        # Preview mode writes separately and never overwrites reviewed artifacts.
        before = (self.models / "temporal_reviewed.json").read_bytes()
        pending_row, pending_meta = _write_synthetic_sample(
            self.data, "WOD-DAY-2", "2026-12-12", "pend_1", "Squat", with_acc=False, seed=777,
        )
        pending_row["decision"] = "pending"
        with redirect_stdout(io.StringIO()):
            prev = temporal.train_temporal(
                rows + [pending_row], self.data, {**pose_by_id, "pend_1": pending_meta}, self.models,
                preview=True, epochs=2, batch_size=8, device="cpu", min_class_samples=3, export_onnx=False,
            )
        self.assertEqual(Path(prev["path"]).name, "temporal_preview.json")
        self.assertEqual((self.models / "temporal_reviewed.json").read_bytes(), before)

    def test_n04_cropping_invariance_n08_acc_gap_n05_no_onnx_and_n09_cache_invalidation(self):
        # N04: padded rep vs unpadded rest with identical static core pose produce identical x_pose.
        sess = self.data / "sessions/s_n04"
        (sess / "poses").mkdir(parents=True)
        kp_core = np.zeros((61, 17, 3), dtype=np.float32)
        kp_core[:, :, 2] = 0.9
        kp_core[:, 5, 1] = -1.0
        kp_core[:, 6, 1] = -1.0
        # Unpadded 2.0s rest clip.
        np.savez_compressed(
            sess / "poses/rest.npz",
            keypoints_rel=kp_core,
            target_present=np.ones((61,), dtype=bool),
            frame_times=np.linspace(0.0, 2.0, 61, dtype=np.float32),
            core_offset_start=np.float32(0.0),
            core_offset_end=np.float32(2.0),
            target_coverage=np.float32(1.0),
        )
        # Padded 5.0s rep clip with identical 2.0s core at [1.5, 3.5].
        kp_pad = np.zeros((151, 17, 3), dtype=np.float32)
        kp_pad[45:106] = kp_core
        np.savez_compressed(
            sess / "poses/rep.npz",
            keypoints_rel=kp_pad,
            target_present=np.ones((151,), dtype=bool),
            frame_times=np.linspace(0.0, 5.0, 151, dtype=np.float32),
            core_offset_start=np.float32(1.5),
            core_offset_end=np.float32(3.5),
            target_coverage=np.float32(1.0),
        )
        t_rest = temporal.load_clip_tensors({"acc_file": ""}, self.data, "sessions/s_n04/poses/rest.npz")
        t_rep = temporal.load_clip_tensors({"acc_file": ""}, self.data, "sessions/s_n04/poses/rep.npz")
        np.testing.assert_allclose(t_rest["x_pose"], t_rep["x_pose"], atol=1e-6)

        # N08: ACC with 1.96s interior gap must not be marked valid.
        (sess / "acc").mkdir(parents=True)
        (sess / "acc/gapped.json").write_text(json.dumps({
            "samples": [[0.0, 0.0, 1.0, 0.0], [0.02, 0.0, 1.0, 0.0], [1.98, 0.0, 1.0, 0.0], [2.0, 0.0, 1.0, 0.0]],
        }))
        t_gap = temporal.load_clip_tensors({"acc_file": "sessions/s_n04/acc/gapped.json"}, self.data, "sessions/s_n04/poses/rest.npz")
        self.assertEqual(float(t_gap["has_acc"]), 0.0)
        self.assertTrue(np.all(t_gap["x_acc"] == 0.0))

        # N05: retrain with --no-onnx removes stale ONNX and blocks --use-onnx.
        rows, pose_by_id = [], {}
        seed = 200
        for d_idx, day in enumerate(("2026-12-10", "2026-12-11")):
            for mov in ("Squat", "Deadlift"):
                for k in range(2):
                    rid = f"n5_{d_idx}_{mov}_{k}"
                    r, pm = _write_synthetic_sample(self.data, f"s_{d_idx}", day, rid, mov, with_acc=True, seed=seed)
                    rows.append(r)
                    pose_by_id[rid] = pm
                    seed += 1
        with redirect_stdout(io.StringIO()):
            temporal.train_temporal(rows, self.data, pose_by_id, self.models, epochs=2, batch_size=4, device="cpu", min_class_samples=3, export_onnx=True)
        self.assertTrue((self.models / "temporal_reviewed.onnx").is_file())
        extra_r, extra_pm = _write_synthetic_sample(self.data, "s_1", "2026-12-11", "n5_rest", "Rest", with_acc=False, seed=300)
        with redirect_stdout(io.StringIO()):
            temporal.train_temporal(
                rows + [extra_r], self.data, {**pose_by_id, "n5_rest": extra_pm}, self.models,
                epochs=2, batch_size=4, device="cpu", min_class_samples=1, export_onnx=False,
            )
        self.assertFalse((self.models / "temporal_reviewed.onnx").exists())
        meta = json.loads((self.models / "temporal_reviewed.json").read_text())
        self.assertEqual(meta["artifacts"]["onnx"], "")
        self.assertEqual(temporal._preferred_artifact(self.models, "reviewed", meta)[0], "torch")
        with self.assertRaises(ValueError):
            temporal.predict_sample(rows[0], self.data, pose_by_id[rows[0]["id"]]["pose_file"], self.models, use_onnx=True)

        # N09: deleting or modifying an input pose file changes prediction_fingerprint.
        fp_before = temporal.prediction_fingerprint("reviewed", meta, self.models, rows, pose_by_id, data_dir=self.data)
        pose_p = self.data / pose_by_id[rows[0]["id"]]["pose_file"]
        pose_p.write_bytes(pose_p.read_bytes())
        fp_after_touch = temporal.prediction_fingerprint("reviewed", meta, self.models, rows, pose_by_id, data_dir=self.data)
        pose_p.unlink()
        fp_after_del = temporal.prediction_fingerprint("reviewed", meta, self.models, rows, pose_by_id, data_dir=self.data)
        self.assertNotEqual(fp_before, fp_after_del)
        self.assertNotEqual(fp_after_touch, fp_after_del)

    def test_select_prediction_model_and_predict_dataset_cache(self):
        rows, pose_by_id = [], {}
        seed = 100
        for d_idx, day in enumerate(("2026-12-10", "2026-12-11")):
            sid = f"WOD-CACHE-{d_idx}"
            for mov in ("Squat", "Deadlift", "Rest"):
                for k in range(2):
                    rid = f"c{d_idx}_{mov}_{k}"
                    row, meta = _write_synthetic_sample(
                        self.data, sid, day, rid, mov, with_acc=(k == 0), seed=seed,
                    )
                    rows.append(row)
                    pose_by_id[rid] = meta
                    seed += 1

        # Only reviewed model (3 classes) -> selects reviewed.
        with redirect_stdout(io.StringIO()):
            temporal.train_temporal(
                rows, self.data, pose_by_id, self.models,
                epochs=3, batch_size=6, device="cpu", min_class_samples=3, seed=7, export_onnx=True,
            )
        selected = temporal.select_prediction_model(self.models)
        self.assertIsNotNone(selected)
        self.assertEqual(selected[0], "reviewed")

        # Preview model with same class count -> tie-breaks to reviewed.
        with redirect_stdout(io.StringIO()):
            temporal.train_temporal(
                rows, self.data, pose_by_id, self.models,
                preview=True, epochs=2, batch_size=6, device="cpu", min_class_samples=3, seed=8, export_onnx=False,
            )
        self.assertEqual(temporal.select_prediction_model(self.models)[0], "reviewed")

        # Preview model with strictly more classes -> selects preview.
        prev_meta_path = self.models / "temporal_preview.json"
        prev_meta = json.loads(prev_meta_path.read_text())
        prev_meta["classes"] = ["Deadlift", "Lunge", "Rest", "Squat"]
        prev_meta_path.write_text(json.dumps(prev_meta))
        self.assertEqual(temporal.select_prediction_model(self.models)[0], "preview")
        # Restore reviewed selection for parity test against predict_sample.
        prev_meta["classes"] = ["Deadlift", "Rest", "Squat"]
        prev_meta_path.write_text(json.dumps(prev_meta))

        # Add a low-coverage clip that should be omitted from predictions.
        low_path = self.data / "sessions/WOD-CACHE-0/poses/low.npz"
        np.savez_compressed(
            low_path,
            keypoints_rel=np.zeros((10, 17, 3), dtype=np.float32),
            target_present=np.zeros((10,), dtype=bool),
            frame_times=np.linspace(0.0, 1.0, 10, dtype=np.float32),
            target_coverage=np.float32(0.05),
        )
        rows_with_low = rows + [dict(rows[0], id="low_clip")]
        pose_with_low = {**pose_by_id, "low_clip": {"pose_file": "sessions/WOD-CACHE-0/poses/low.npz", "target_coverage": 0.05}}

        doc = temporal.predict_dataset(rows_with_low, self.data, pose_with_low, self.models, batch_size=4)
        self.assertIsNotNone(doc)
        self.assertEqual(doc["model_mode"], "reviewed")
        self.assertEqual(doc["backend"], "onnx")
        self.assertNotIn("low_clip", doc["predictions"])
        self.assertEqual(len(doc["predictions"]), len(rows))
        cache_path = self.models / "temporal_predictions.json"
        self.assertTrue(cache_path.is_file())

        # Matches single-sample ONNX inference.
        sample = rows[0]
        single = temporal.predict_sample(sample, self.data, pose_by_id[sample["id"]]["pose_file"], self.models, use_onnx=True)
        cached_pred = doc["predictions"][sample["id"]]
        self.assertEqual(cached_pred["pred"], single["predicted"])
        self.assertAlmostEqual(cached_pred["conf"], single["confidence"], places=3)
        self.assertTrue(cached_pred["trained"])

        # Reuses cache when fingerprint matches.
        fp1 = doc["fingerprint"]
        self.assertEqual(doc["version"], temporal.PRED_CACHE_VERSION)
        cache_mtime = cache_path.stat().st_mtime_ns
        doc2 = temporal.predict_dataset(rows_with_low, self.data, pose_with_low, self.models, batch_size=4)
        self.assertEqual(doc2["fingerprint"], fp1)
        self.assertEqual(cache_path.stat().st_mtime_ns, cache_mtime)

        # Legacy version 2 cache is recomputed and upgraded to v3.
        legacy_doc = dict(doc, version=2)
        cache_path.write_text(json.dumps(legacy_doc))
        doc_up = temporal.predict_dataset(rows_with_low, self.data, pose_with_low, self.models, batch_size=4)
        self.assertEqual(doc_up["version"], 3)
        self.assertEqual(json.loads(cache_path.read_text())["version"], 3)

        # Invalidates cache when dataset rows change.
        extra_row, extra_meta = _write_synthetic_sample(
            self.data, "WOD-CACHE-1", "2026-12-11", "c_extra", "Squat", with_acc=False, seed=555,
        )
        doc3 = temporal.predict_dataset(rows_with_low + [extra_row], self.data, {**pose_with_low, "c_extra": extra_meta}, self.models, batch_size=4)
        self.assertNotEqual(doc3["fingerprint"], fp1)
        self.assertIn("c_extra", doc3["predictions"])

    def test_incompatible_legacy_model_is_ignored_or_rejected(self):
        rows, pose_by_id = [], {}
        seed = 300
        for d_idx, day in enumerate(("2026-12-10", "2026-12-11")):
            sid = f"WOD-COMPAT-{d_idx}"
            for mov in ("Squat", "Deadlift"):
                for k in range(2):
                    rid = f"cm{d_idx}_{mov}_{k}"
                    row, meta = _write_synthetic_sample(
                        self.data, sid, day, rid, mov, with_acc=True, seed=seed,
                    )
                    rows.append(row)
                    pose_by_id[rid] = meta
                    seed += 1

        # Legacy v1 metadata (missing feature_version, 88 pose channels).
        legacy_meta = {
            "classes": ["Deadlift", "Lunge", "Rest", "Squat"],
            "artifacts": {"pt": "temporal_preview.pt", "onnx": "temporal_preview.onnx"},
            "config": {"preprocess_version": 1, "pose_channels": 88, "acc_channels": 5},
        }
        v2_meta = {
            "feature_version": temporal.PREPROCESS_VERSION,
            "classes": ["Deadlift", "Squat"],
            "artifacts": {"pt": "temporal_reviewed.pt", "onnx": ""},
            "config": {
                "preprocess_version": temporal.PREPROCESS_VERSION,
                "pose_channels": temporal.POSE_CHANNELS,
                "acc_channels": temporal.ACC_CHANNELS,
            },
        }
        self.assertFalse(temporal.is_compatible_model(legacy_meta))
        self.assertTrue(temporal.is_compatible_model(v2_meta))

        self.models.mkdir(parents=True, exist_ok=True)
        (self.models / "temporal_preview.json").write_text(json.dumps(legacy_meta))
        (self.models / "temporal_preview.onnx").write_bytes(b"stale-onnx")
        (self.models / "temporal_preview.pt").write_bytes(b"stale-pt")

        # Only legacy v1 exists -> select_prediction_model and predict_dataset return None without invoking ORT.
        self.assertIsNone(temporal.select_prediction_model(self.models))
        self.assertIsNone(temporal.predict_dataset(rows, self.data, pose_by_id, self.models))

        # Single-sample prediction raises a clear Korean ValueError asking to retrain.
        sample = rows[0]
        p_file = pose_by_id[sample["id"]]["pose_file"]
        with self.assertRaises(ValueError) as ctx:
            temporal.predict_sample(sample, self.data, p_file, self.models, preview=True, use_onnx=True)
        self.assertIn("재학습", str(ctx.exception))

        # Even if v1 preview has more classes, a compatible v2 reviewed model is chosen instead.
        with redirect_stdout(io.StringIO()):
            temporal.train_temporal(
                rows, self.data, pose_by_id, self.models,
                epochs=2, batch_size=4, device="cpu", min_class_samples=3, export_onnx=False,
            )
        selected = temporal.select_prediction_model(self.models)
        self.assertIsNotNone(selected)
        self.assertEqual(selected[0], "reviewed")

    def test_n04_core_only_coverage_and_boundary_clamping(self):
        sess = self.data / "sessions/s_n04_core"
        (sess / "poses").mkdir(parents=True)

        # Case 1: 5s clip where core [1.5, 3.5) is 0% detected and padding is 100% detected -> rejected.
        ft1 = np.arange(0, 150, dtype=np.float32) / 30.0
        pres1 = (ft1 < 1.5) | (ft1 >= 3.5)
        kp1 = np.ones((150, 17, 3), dtype=np.float32) * 0.5
        np.savez_compressed(
            sess / "poses/core_hidden.npz",
            keypoints_rel=kp1,
            target_present=pres1,
            frame_times=ft1,
            core_offset_start=np.float32(1.5),
            core_offset_end=np.float32(3.5),
            target_coverage=np.float32(0.58),  # stale padded coverage from older pose.py
        )
        self.assertIsNone(temporal.load_clip_tensors({"acc_file": ""}, self.data, "sessions/s_n04_core/poses/core_hidden.npz", min_coverage=0.2))

        # Case 2: 3.6s clip where core [1.5, 2.1) (0.6s) is 100% detected and padding is 0% -> accepted.
        ft2 = np.arange(0, 108, dtype=np.float32) / 30.0
        pres2 = (ft2 >= 1.5 - 1e-6) & (ft2 < 2.1 - 1e-6)
        kp2 = np.full((108, 17, 3), 0.25, dtype=np.float32)
        np.savez_compressed(
            sess / "poses/core_visible.npz",
            keypoints_rel=kp2,
            target_present=pres2,
            frame_times=ft2,
            core_offset_start=np.float32(1.5),
            core_offset_end=np.float32(2.1),
            target_coverage=np.float32(0.176),  # stale padded coverage
        )
        t_vis = temporal.load_clip_tensors({"acc_file": ""}, self.data, "sessions/s_n04_core/poses/core_visible.npz", min_coverage=0.2)
        self.assertIsNotNone(t_vis)
        self.assertTrue(np.all(t_vis["x_pose"][85] == 1.0))

        # Case 3: core x=0.25 for 60 frames [1.5, 3.5), padding immediately after has x=1.0 -> no bleed.
        ft3 = np.arange(0, 150, dtype=np.float32) / 30.0
        kp3 = np.full((150, 17, 3), 0.25, dtype=np.float32)
        kp3[:, :, 2] = 0.9
        kp3[ft3 >= 3.5 - 1e-6, :, 0] = 1.0
        np.savez_compressed(
            sess / "poses/boundary.npz",
            keypoints_rel=kp3,
            target_present=np.ones((150,), dtype=bool),
            frame_times=ft3,
            core_offset_start=np.float32(1.5),
            core_offset_end=np.float32(3.5),
            target_coverage=np.float32(1.0),
        )
        t_bnd = temporal.load_clip_tensors({"acc_file": ""}, self.data, "sessions/s_n04_core/poses/boundary.npz")
        self.assertIsNotNone(t_bnd)
        np.testing.assert_allclose(t_bnd["x_pose"][0, -1], 0.25, atol=1e-6)
        np.testing.assert_allclose(t_bnd["x_pose"][51, -1], 0.0, atol=1e-6)

    def test_d04_cross_day_cv_holds_when_only_rest_overlaps_and_reports_exercise_metrics(self):
        # Rest-only overlap across days: Day 1 Squat x3 + Rest x3, Day 2 Wallball Shot x3 + Rest x3.
        rows, pose_by_id = [], {}
        seed = 100
        for day, sid, ex in (
            ("2026-12-16", "s_d1", "Squat"),
            ("2026-12-17", "s_d2", "Wallball Shot"),
        ):
            for i in range(3):
                r_ex, p_ex = _write_synthetic_sample(self.data, sid, day, f"{sid}_ex{i}", ex, with_acc=False, seed=seed)
                seed += 1
                r_rs, p_rs = _write_synthetic_sample(self.data, sid, day, f"{sid}_rs{i}", "Rest", with_acc=False, seed=seed)
                seed += 1
                rows.extend([r_ex, r_rs])
                pose_by_id[r_ex["id"]] = p_ex
                pose_by_id[r_rs["id"]] = p_rs

        out_dir = self.data / "models_d04_hold"
        with redirect_stdout(io.StringIO()):
            summary = temporal.train_temporal(
                rows, self.data, pose_by_id, out_dir,
                epochs=2, batch_size=4, device="cpu", min_class_samples=3, export_onnx=False,
            )
        hold = summary["evaluation"]["latest_day_holdout"]
        cv = summary["evaluation"]["cross_day_group_kfold"]
        self.assertFalse(hold["evaluated"])
        self.assertFalse(cv["evaluated"])
        self.assertEqual(cv["exercise_scored"], 0)
        self.assertEqual(cv["rest_scored"], 6)
        self.assertEqual(set(cv["per_day"].keys()), {"2026-12-16", "2026-12-17"})
        self.assertEqual(cv["per_day"]["2026-12-16"]["excluded_unsupported"], {"Squat": 3})
        self.assertEqual(cv["per_day"]["2026-12-17"]["excluded_unsupported"], {"Wallball Shot": 3})

        # Control: overlapping Squat + Rest on both days -> evaluated=True with exercise_macro_f1.
        rows_ok, poses_ok = [], {}
        for day, sid in (("2026-12-16", "c_d1"), ("2026-12-17", "c_d2")):
            for i in range(3):
                r_ex, p_ex = _write_synthetic_sample(self.data, sid, day, f"{sid}_sq{i}", "Squat", with_acc=False, seed=seed)
                seed += 1
                r_rs, p_rs = _write_synthetic_sample(self.data, sid, day, f"{sid}_rs{i}", "Rest", with_acc=False, seed=seed)
                seed += 1
                rows_ok.extend([r_ex, r_rs])
                poses_ok[r_ex["id"]] = p_ex
                poses_ok[r_rs["id"]] = p_rs
        out_ok = self.data / "models_d04_ok"
        with redirect_stdout(io.StringIO()):
            res_ok = temporal.train_temporal(
                rows_ok, self.data, poses_ok, out_ok,
                epochs=2, batch_size=4, device="cpu", min_class_samples=3, export_onnx=False,
            )
        cv_ok = res_ok["evaluation"]["cross_day_group_kfold"]
        self.assertTrue(cv_ok["evaluated"])
        self.assertEqual(cv_ok["exercise_scored"], 6)
        self.assertEqual(cv_ok["rest_scored"], 6)
        self.assertIsNotNone(cv_ok["exercise_macro_f1"])
        self.assertEqual(set(cv_ok["per_day"].keys()), {"2026-12-16", "2026-12-17"})

    def test_n04_truncated_clip_with_explicit_core_is_rejected_while_legacy_still_loads(self):
        sess = self.data / "sessions/s_n04_trunc"
        (sess / "poses").mkdir(parents=True)

        # Truncated at 1.0s (30 frames) while explicit core is [1.5, 3.5) -> rejected.
        ft = np.arange(0, 30, dtype=np.float32) / 30.0
        kp = np.full((30, 17, 3), 0.5, dtype=np.float32)
        np.savez_compressed(
            sess / "poses/trunc.npz",
            keypoints_rel=kp,
            target_present=np.ones((30,), dtype=bool),
            frame_times=ft,
            core_offset_start=np.float32(1.5),
            core_offset_end=np.float32(3.5),
            target_coverage=np.float32(1.0),
        )
        self.assertIsNone(temporal.load_clip_tensors({"acc_file": ""}, self.data, "sessions/s_n04_trunc/poses/trunc.npz"))

        # Only 1 frame inside explicit core [0.95, 3.5) -> rejected (< 2 core frames).
        np.savez_compressed(
            sess / "poses/one_frame.npz",
            keypoints_rel=kp,
            target_present=np.ones((30,), dtype=bool),
            frame_times=ft,
            core_offset_start=np.float32(0.95),
            core_offset_end=np.float32(3.5),
            target_coverage=np.float32(1.0),
        )
        self.assertIsNone(temporal.load_clip_tensors({"acc_file": ""}, self.data, "sessions/s_n04_trunc/poses/one_frame.npz"))

        # Legacy npz without core_offset fields and row without core bounds -> still loads.
        np.savez_compressed(
            sess / "poses/legacy.npz",
            keypoints_rel=kp,
            target_present=np.ones((30,), dtype=bool),
            frame_times=ft,
            target_coverage=np.float32(1.0),
        )
        self.assertIsNotNone(temporal.load_clip_tensors({"acc_file": ""}, self.data, "sessions/s_n04_trunc/poses/legacy.npz"))

    def test_d04_planned_vs_evaluated_folds_and_exact_per_day_accounting(self):
        # Day1: Squat 3 + Rest 1 (total 4); Day2: Squat 3 + Rest 3 (total 6).
        # With min_class_samples=3, Fold holding out Day1 has train=[Day2: Squat 3, Rest 3] -> evaluated (4 samples).
        # Fold holding out Day2 has train=[Day1: Squat 3, Rest 1] -> only 1 class >= 3 -> skipped!
        rows = []
        poses = {}
        seed = 200
        for i in range(3):
            r, p = _write_synthetic_sample(self.data, "d1", "2026-12-10", f"d1_sq{i}", "Squat", with_acc=False, seed=seed)
            rows.append(r); poses[r["id"]] = p; seed += 1
        r, p = _write_synthetic_sample(self.data, "d1", "2026-12-10", "d1_rs0", "Rest", with_acc=False, seed=seed)
        rows.append(r); poses[r["id"]] = p; seed += 1
        for i in range(3):
            r, p = _write_synthetic_sample(self.data, "d2", "2026-12-11", f"d2_sq{i}", "Squat", with_acc=False, seed=seed)
            rows.append(r); poses[r["id"]] = p; seed += 1
        for i in range(3):
            r, p = _write_synthetic_sample(self.data, "d2", "2026-12-11", f"d2_rs{i}", "Rest", with_acc=False, seed=seed)
            rows.append(r); poses[r["id"]] = p; seed += 1

        with redirect_stdout(io.StringIO()):
            res = temporal.train_temporal(
                rows, self.data, poses, self.data / "models_d04_fold",
                epochs=2, batch_size=4, device="cpu", min_class_samples=3, export_onnx=False,
            )
        cv = res["evaluation"]["cross_day_group_kfold"]
        self.assertTrue(cv["evaluated"])
        self.assertEqual(cv["planned_folds"], 2)
        self.assertEqual(cv["folds"], 1)
        self.assertEqual(cv["skipped_folds"], 1)
        self.assertEqual(cv["scored"], 4)
        self.assertEqual(cv["excluded_unsupported"], {"Rest": 3})
        self.assertEqual(cv["skipped_fold_samples"], {"Squat": 3})
        total_acct = (
            cv["scored"]
            + sum(cv["excluded_unsupported"].values())
            + sum(cv["skipped_fold_samples"].values())
        )
        self.assertEqual(total_acct, 10)
        d1 = cv["per_day"]["2026-12-10"]
        d2 = cv["per_day"]["2026-12-11"]
        self.assertEqual(d1["exercise_scored"] + d1["rest_scored"] + sum(d1["excluded_unsupported"].values()) + d1["skipped_fold"], 4)
        self.assertEqual(d2["exercise_scored"] + d2["rest_scored"] + sum(d2["excluded_unsupported"].values()) + d2["skipped_fold"], 6)
        self.assertEqual(d2["skipped_fold"], 3)

    def test_n04_truncated_clip_with_two_remaining_core_frames_is_rejected(self):
        sess = self.data / "sessions/s_n04_2f"
        (sess / "poses").mkdir(parents=True)

        # 30fps truncated at frame 47 (t=0..46/30=1.533s), core=[1.5, 3.5] -> only 2 core frames remain.
        ft_trunc = np.arange(0, 47, dtype=np.float32) / 30.0
        kp_trunc = np.full((47, 17, 3), 0.5, dtype=np.float32)
        np.savez_compressed(
            sess / "poses/trunc2f.npz",
            keypoints_rel=kp_trunc,
            target_present=np.ones((47,), dtype=bool),
            frame_times=ft_trunc,
            core_offset_start=np.float32(1.5),
            core_offset_end=np.float32(3.5),
            target_coverage=np.float32(1.0),
        )
        self.assertIsNone(temporal.load_clip_tensors({"acc_file": ""}, self.data, "sessions/s_n04_2f/poses/trunc2f.npz"))

        # Normal clip 1 frame short of core end (3.467s vs 3.5s) -> still loads.
        ft_ok = np.arange(0, 105, dtype=np.float32) / 30.0
        kp_ok = np.full((105, 17, 3), 0.5, dtype=np.float32)
        np.savez_compressed(
            sess / "poses/ok_1f.npz",
            keypoints_rel=kp_ok,
            target_present=np.ones((105,), dtype=bool),
            frame_times=ft_ok,
            core_offset_start=np.float32(1.5),
            core_offset_end=np.float32(3.5),
            target_coverage=np.float32(1.0),
        )
        self.assertIsNotNone(temporal.load_clip_tensors({"acc_file": ""}, self.data, "sessions/s_n04_2f/poses/ok_1f.npz"))

    def test_sample_weighted_smoothed_ce_is_class_invariant_and_unbiased_on_imbalanced_fit(self):
        # 1. Direct optimization test: both w=0.25 (majority) and w=3.0 (rare) converge to 0.95 + 0.05/24 ≈ 0.9521.
        num_classes = 24
        cw = torch.ones((num_classes,), dtype=torch.float32)
        cw[0] = 0.25
        cw[1] = 3.0
        p_opt = {}
        for cls_idx in (0, 1):
            logits = torch.zeros((1, num_classes), requires_grad=True)
            opt = torch.optim.Adam([logits], lr=0.1)
            target = torch.tensor([cls_idx], dtype=torch.long)
            for _ in range(500):
                opt.zero_grad()
                loss = temporal._sample_weighted_smoothed_ce(logits, target, cw, label_smoothing=0.05)
                loss.backward()
                opt.step()
            p_opt[cls_idx] = float(torch.softmax(logits.detach(), dim=-1)[0, cls_idx])
        self.assertGreater(p_opt[0], 0.93)
        self.assertLess(p_opt[0], 0.97)
        self.assertGreater(p_opt[1], 0.93)
        self.assertLess(p_opt[1], 0.97)
        self.assertLess(abs(p_opt[0] - p_opt[1]), 0.01)

        # 2. End-to-end imbalanced _fit_fold test: majority class confidence stays well above 0.85.
        classes = ["Deadlift", "Double-under", "Rest", "Squat"]
        c2i = {c: i for i, c in enumerate(classes)}
        counts = {"Double-under": 60, "Squat": 6, "Deadlift": 6, "Rest": 6}
        xs_p, xs_a, xs_h, ys = [], [], [], []
        seed = 900
        for mov, cnt in counts.items():
            for k in range(cnt):
                if mov == "Double-under":
                    row, meta = _write_synthetic_sample(self.data, "imb", "2026-12-10", f"du_{k}", "Squat", with_acc=False, seed=seed)
                    # Give Double-under a distinct fast-oscillating vertical bounce pattern.
                    p_path = self.data / meta["pose_file"]
                    npz = np.load(p_path)
                    kp = npz["keypoints_rel"].copy()
                    t_arr = npz["frame_times"]
                    bounce = np.sin(np.linspace(0.0, 8.0 * np.pi, len(t_arr), dtype=np.float32))
                    kp[:, 15, 1] = 0.8 + 0.5 * bounce
                    kp[:, 16, 1] = 0.8 + 0.5 * bounce
                    kp[:, 7, 0] = -0.7 - 0.3 * np.cos(np.linspace(0.0, 8.0 * np.pi, len(t_arr), dtype=np.float32))
                    kp[:, 8, 0] = 0.7 + 0.3 * np.cos(np.linspace(0.0, 8.0 * np.pi, len(t_arr), dtype=np.float32))
                    np.savez_compressed(
                        p_path,
                        keypoints_rel=kp,
                        target_present=npz["target_present"],
                        frame_times=t_arr,
                        core_offset_start=npz["core_offset_start"],
                        core_offset_end=npz["core_offset_end"],
                        target_coverage=npz["target_coverage"],
                    )
                else:
                    row, meta = _write_synthetic_sample(self.data, "imb", "2026-12-10", f"{mov}_{k}", mov, with_acc=False, seed=seed)
                tensors = temporal.load_clip_tensors(row, self.data, meta["pose_file"])
                xs_p.append(tensors["x_pose"])
                xs_a.append(tensors["x_acc"])
                xs_h.append(float(tensors["has_acc"]))
                ys.append(c2i[mov])
                seed += 1
        xp = np.stack(xs_p, axis=0)
        xa = np.stack(xs_a, axis=0)
        xh = np.asarray(xs_h, dtype=np.float32)
        y = np.asarray(ys, dtype=np.int64)
        model = temporal._fit_fold(
            xp, xa, xh, y, len(classes),
            epochs=25, batch_size=16, lr=3e-3, device=torch.device("cpu"), seed=42,
        )
        logits = temporal._predict_batch(model, xp, xa, xh, torch.device("cpu"))
        probs = torch.softmax(torch.from_numpy(logits), dim=-1).numpy()
        du_mask = y == c2i["Double-under"]
        du_acc = float((probs[du_mask].argmax(axis=1) == c2i["Double-under"]).mean())
        du_med_conf = float(np.median(probs[du_mask].max(axis=1)))
        self.assertGreaterEqual(du_acc, 0.95)
        self.assertGreaterEqual(du_med_conf, 0.88)
