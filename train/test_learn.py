import io
import json
import tempfile
import unittest
from contextlib import ExitStack, redirect_stdout
from pathlib import Path

from learn import (
    expected_session_models,
    model_status,
    predict,
    sample_trained_state,
    session_train_status,
    train,
)


def sample(n, day, label, decision="accept", sensor=True):
    row = dict(id=str(n), day=f"2026-10-{day:02d}", session_id=f"session-{day}",
               movement=label, decision=decision)
    index = ["Squat", "Deadlift", "Press", "Rest"].index(label)
    row.update({f"video_{i}": str(int(i == index)) for i in range(8)})
    keys = ["acc_x", "acc_y", "acc_z", "sd_x", "sd_y", "sd_z", "sd_norm"]
    row.update({k: str(int(i == index)) if sensor else "" for i, k in enumerate(keys)})
    return row


class MotionLearning(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.out = Path(folder.name)
        contexts = ExitStack()
        self.addCleanup(contexts.close)
        contexts.enter_context(redirect_stdout(io.StringIO()))

    def test_whole_day_holdout_then_all_samples_for_final_model(self):
        rows = [sample(1, 10, "Squat"), sample(2, 10, "Deadlift"),
                sample(3, 11, "Deadlift"), sample(4, 11, "Squat"), sample(5, 11, "Press")]
        rows[-1]["session_id"] = "second-workout-on-the-same-day"
        result = train(rows, self.out)
        self.assertEqual(result["selected"], 5)
        artifact = json.loads(Path(result["path"]).read_text())
        for key in ("video", "sensor"):
            report = result["evaluation"][key]
            self.assertEqual(report["day"], "2026-10-11")
            self.assertEqual((report["train_count"], report["test_count"]), (2, 3))
            self.assertEqual((report["correct"], report["scored"]), (2, 2))
            self.assertEqual(report["unsupported"], {"Press": 1})
            self.assertEqual(report["majority_accuracy"], 0.5)
            self.assertEqual(artifact["models"][key]["counts"], {"Squat": 2, "Deadlift": 2, "Press": 1})
        self.assertEqual(artifact["models"]["video"]["mean"][2], 0.2)
        self.assertEqual(artifact["eval_holdout_day"], "2026-10-11")
        self.assertEqual(artifact["trained_sample_ids"], ["1", "2", "3", "4", "5"])
        self.assertEqual(artifact["trained_sessions"], {
            "second-workout-on-the-same-day": {
                "day": "2026-10-11", "count": 1, "sample_ids": ["5"],
                "label_fingerprint": artifact["trained_sessions"]["second-workout-on-the-same-day"]["label_fingerprint"],
                "models": ["sensor", "video"],
            },
            "session-10": {
                "day": "2026-10-10", "count": 2, "sample_ids": ["1", "2"],
                "label_fingerprint": artifact["trained_sessions"]["session-10"]["label_fingerprint"],
                "models": ["sensor", "video"],
            },
            "session-11": {
                "day": "2026-10-11", "count": 2, "sample_ids": ["3", "4"],
                "label_fingerprint": artifact["trained_sessions"]["session-11"]["label_fingerprint"],
                "models": ["sensor", "video"],
            },
        })
        # R03: relabeling Deadlift -> Squat with same sample IDs marks session stale.
        relabeled = [s1_row for s1_row in (dict(rows[0]), dict(rows[1], movement="Squat"))]
        self.assertEqual(
            session_train_status({"status": "ready", "session_id": "session-10"}, relabeled, artifact),
            ("stale", "판정변경(재학습필요)"),
        )
        self.assertEqual(predict(rows[0], artifact), {"sensor": "Squat", "video": "Squat"})
        again = train(list(reversed(rows)), self.out)
        self.assertEqual(json.loads(Path(again["path"]).read_text()), artifact)

    def test_disjoint_days_fit_but_cannot_estimate_accuracy(self):
        rows = [sample(1, 10, "Press"), sample(2, 11, "Squat"), sample(3, 11, "Deadlift")]
        result = train(rows, self.out)
        self.assertTrue(Path(result["path"]).is_file())
        for report in result["evaluation"].values():
            self.assertFalse(report["evaluated"])
            self.assertNotIn("accuracy", report)

    def test_review_and_preview_are_independent_and_missing_sensor_is_not_imputed(self):
        rows = [sample(1, 10, "Squat"), sample(2, 10, "Deadlift", sensor=False),
                sample(3, 11, "Press", "pending"), sample(4, 11, "Press", "reject"),
                sample(5, 11, "Rest")]
        reviewed = train(rows, self.out)
        before = (self.out / "reviewed.json").read_bytes()
        self.assertNotIn("sensor", json.loads(before)["models"])
        self.assertEqual(reviewed["evaluation"]["sensor"]["missing"], 1)
        preview = train(rows, self.out, preview=True)
        self.assertEqual((reviewed["selected"], preview["selected"]), (2, 3))
        self.assertEqual(Path(preview["path"]).name, "preview.json")
        self.assertEqual((self.out / "reviewed.json").read_bytes(), before)
        self.assertIsNone(train(rows[:1], self.out)["path"])
        self.assertEqual((self.out / "reviewed.json").read_bytes(), before)

    def test_duplicate_samples_and_inconsistent_session_dates_fail_before_writing(self):
        row = sample(1, 10, "Press")
        with self.assertRaises(ValueError):
            train([row, row], self.out)
        with self.assertRaises(ValueError):
            train([row, dict(row, id="2", day="2026-10-11")], self.out)
        self.assertFalse(list(self.out.iterdir()))

    def test_session_train_status_and_sample_trained_state(self):
        self.assertEqual(session_train_status({"status": "skipped", "session_id": "s"}, [], {}), ("skipped", "반복없음"))
        self.assertEqual(session_train_status({"status": "queued", "session_id": "s"}, [], {}), ("unsynced", "미수집"))
        self.assertEqual(session_train_status({"status": "failed", "session_id": "s"}, [], {}), ("unsynced", "미수집"))

        s1_rows = [sample(1, 10, "Squat"), sample(2, 10, "Deadlift")]
        s2_rows = [sample(3, 11, "Squat", "pending"), sample(4, 11, "Deadlift", "pending")]
        s1_item = {"status": "ready", "session_id": "session-10"}
        s2_item = {"status": "ready", "session_id": "session-11"}
        self.assertEqual(session_train_status(s1_item, s1_rows, {}), ("untrained", "미학습(재학습필요)"))
        self.assertEqual(session_train_status(s2_item, s2_rows, {}), ("needs_review", "검수대기(대기 2)"))
        self.assertEqual(session_train_status(s2_item, [sample(5, 11, "Rest")], {}), ("no_accepted", "채택없음"))

        legacy = {"version": 1, "models": {}}
        self.assertEqual(session_train_status(s1_item, s1_rows, legacy), ("needs_retrain", "재학습필요(이력미기록)"))
        self.assertEqual(sample_trained_state("1", legacy), "unknown")

        result = train(s1_rows, self.out)
        artifact = json.loads(Path(result["path"]).read_text())
        self.assertEqual(sample_trained_state("1", artifact), "trained")
        self.assertEqual(sample_trained_state("3", artifact), "untrained")
        self.assertEqual(session_train_status(s1_item, s1_rows, artifact), ("trained", "학습완료"))
        self.assertEqual(
            session_train_status(s1_item, s1_rows + [sample(9, 10, "Press", "pending")], artifact),
            ("partial_trained", "일부학습(대기 1)"),
        )
        self.assertEqual(
            session_train_status(s1_item, [s1_rows[0], dict(s1_rows[1], decision="reject")], artifact),
            ("stale", "판정변경(재학습필요)"),
        )
        s2_accepted = [dict(s2_rows[0], decision="accept"), dict(s2_rows[1], decision="accept")]
        self.assertEqual(session_train_status(s2_item, s2_accepted, artifact), ("untrained", "미학습(재학습필요)"))

        # R03: legacy model lacking feature_version/label_fingerprint reports unknown provenance, never latest/trained.
        legacy_no_fp = {
            "version": 1,
            "trained_sample_ids": ["1", "2"],
            "trained_sessions": {"session-10": {"day": "2026-10-10", "count": 2, "sample_ids": ["1", "2"], "models": ["sensor", "video"]}},
            "models": {},
        }
        self.assertEqual(model_status(s1_rows, legacy_no_fp)[0], "unknown_provenance")
        self.assertEqual(session_train_status(s1_item, s1_rows, legacy_no_fp), ("needs_retrain", "재학습필요(이력미확인)"))

        # R03: restoring sensor values on previously video-only accepted rows marks model & session stale until retrained.
        video_only = [sample(1, 10, "Squat", sensor=False), sample(2, 10, "Deadlift", sensor=False)]
        res_v = train(video_only, self.out)
        art_v = json.loads(Path(res_v["path"]).read_text())
        self.assertEqual(model_status(video_only, art_v)[0], "latest")
        restored = [sample(1, 10, "Squat", sensor=True), sample(2, 10, "Deadlift", sensor=True)]
        self.assertEqual(model_status(restored, art_v)[0], "stale_inputs")
        exp_m = expected_session_models("session-10", restored)
        self.assertEqual(session_train_status(s1_item, restored, art_v, expected_models=exp_m), ("stale", "입력변경(재학습필요)"))
        res_vs = train(restored, self.out)
        art_vs = json.loads(Path(res_vs["path"]).read_text())
        self.assertEqual(model_status(restored, art_vs)[0], "latest")
        self.assertEqual(session_train_status(s1_item, restored, art_vs, expected_models=exp_m), ("trained", "학습완료"))
