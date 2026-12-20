import json
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path

try:
    import cv2  # noqa: F401
    import numpy as np
    import supervision as sv  # noqa: F401
    import trackers  # noqa: F401
    import pose

    HAS_POSE_DEPS = True
except ImportError:
    HAS_POSE_DEPS = False


@unittest.skipUnless(HAS_POSE_DEPS, "ML pose deps required (run with train/.venv/bin/python)")
class PoseExtractionTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.dir = Path(tmp.name)

    def test_box_conversions_and_iou(self):
        xyxy = pose.anchor_to_xyxy([100, 200, 900, 600], 1000, 500)
        self.assertEqual([round(float(v), 1) for v in xyxy], [200.0, 50.0, 600.0, 450.0])
        self.assertEqual(pose.xyxy_to_norm_yxyx(xyxy, 1000, 500), [100.0, 200.0, 900.0, 600.0])
        self.assertAlmostEqual(pose.bbox_iou(xyxy, xyxy), 1.0)
        self.assertAlmostEqual(pose.bbox_iou([0, 0, 10, 10], [20, 20, 30, 30]), 0.0)
        self.assertAlmostEqual(pose.bbox_iou([0, 0, 10, 10], [5, 0, 15, 10]), 50.0 / 150.0, places=5)

    def test_normalize_pose_sequence_centering_scaling_and_masking(self):
        kpts = np.zeros((3, 17, 2), dtype=np.float32)
        scores = np.full((3, 17), 0.9, dtype=np.float32)
        # Frame 0: visible hips (11,12) at y=200 and shoulders (5,6) at y=100 -> torso length 100.
        kpts[0, 5] = [80, 100]
        kpts[0, 6] = [120, 100]
        kpts[0, 11] = [80, 200]
        kpts[0, 12] = [120, 200]
        kpts[0, 0] = [100, 50]
        # Frame 1: hips occluded -> falls back to shoulder midpoint and clip median torso (100).
        kpts[1] = kpts[0]
        scores[1, 11] = 0.0
        scores[1, 12] = 0.0
        # Frame 2: target absent -> all zeros.
        kpts[2] = kpts[0]
        present = np.array([True, True, False], dtype=bool)

        kp_img, kp_rel = pose.normalize_pose_sequence(kpts, scores, present, 200, 400)
        self.assertEqual(kp_img.dtype, np.float32)
        self.assertEqual(kp_rel.shape, (3, 17, 3))
        np.testing.assert_allclose(kp_img[0, 0, :2], [0.5, 50.0 / 400.0], atol=1e-5)
        np.testing.assert_allclose(kp_rel[0, 11, :2], [-0.2, 0.0], atol=1e-5)
        np.testing.assert_allclose(kp_rel[0, 0, :2], [0.0, -1.5], atol=1e-5)
        # Shoulder-centered frame 1 nose is -0.5 torso lengths above shoulders.
        np.testing.assert_allclose(kp_rel[1, 0, :2], [0.0, -0.5], atol=1e-5)
        self.assertTrue(np.all(kp_img[2] == 0.0))
        self.assertTrue(np.all(kp_rel[2] == 0.0))

    def test_target_track_selector_locks_avoids_swap_and_handles_frame0(self):
        anchors = [dict(t=0.0, box_2d=[200, 100, 800, 400], confidence=0.95)]
        sel = pose.TargetTrackSelector(anchors, 1000, 1000)
        target_box = [100, 200, 400, 800]
        bystander_box = [600, 200, 900, 800]

        # Frame 0 unconfirmed track_id == -1 selects target without locking -1.
        idx, _ = sel.select(0.0, [-1, -1], [target_box, bystander_box])
        self.assertEqual(idx, 0)
        self.assertIsNone(sel.locked_id)

        # Frame 1 confirmed locks track 7.
        idx, _ = sel.select(0.03, [7, 8], [target_box, bystander_box])
        self.assertEqual(idx, 0)
        self.assertEqual(sel.locked_id, 7)

        # Teleporting track 7 to bystander rejects continuity and re-anchors to track 9.
        idx, _ = sel.select(0.2, [7, 9], [bystander_box, target_box])
        self.assertEqual(idx, 1)
        self.assertEqual(sel.locked_id, 9)
        self.assertEqual(sel.id_switches, 1)

        # When track 9 disappears and only bystander remains, report target_lost (None).
        idx, _ = sel.select(0.5, [8], [bystander_box])
        self.assertIsNone(idx)

        # No-anchor selector: single person allowed initially, multiple persons refused.
        no_anchor = pose.TargetTrackSelector([], 1000, 1000)
        self.assertEqual(no_anchor.select(0.0, [7], [target_box])[0], 0)
        # R01: after acquiring track 7, disappearing and leaving only distant bystander 8 must return None.
        self.assertIsNone(no_anchor.select(0.1, [8], [bystander_box])[0])
        no_anchor_multi = pose.TargetTrackSelector([], 1000, 1000)
        self.assertIsNone(no_anchor_multi.select(0.0, [1, 2], [target_box, bystander_box])[0])

    def test_select_qa_clips_prioritizes_worst_and_spread(self):
        rows = [
            dict(id=f"r{i:03d}", movement="Squat" if i % 2 == 0 else "Deadlift",
                 target_coverage=0.95, mean_kpt_score=0.9)
            for i in range(60)
        ]
        rows[10]["target_coverage"] = 0.2
        rows[20]["target_coverage"] = 0.4
        rows[30]["mean_kpt_score"] = 0.3
        picked = pose.select_qa_clips(rows, max_qa=5)
        self.assertEqual(len(picked), 3)  # round(60 * 0.05) == 3
        picked_ids = {r["id"] for r in picked}
        self.assertTrue({"r010", "r020", "r030"} <= picked_ids)

    @unittest.skipUnless(shutil.which("ffmpeg") and shutil.which("ffprobe"), "FFmpeg required")
    def test_extract_clip_pose_and_run_pose_extraction_with_qa_preview(self):
        sid = "WOD-20261216-01TESTPOSE0000000000000000"
        data = self.dir / "data"
        sess_dir = data / "sessions" / sid
        (sess_dir / "clips").mkdir(parents=True)
        (sess_dir / "bouts").mkdir(parents=True)

        clip_path = sess_dir / "clips/r00001.mp4"
        bout_path = sess_dir / "bouts/b00001.mp4"
        subprocess.run([
            "ffmpeg", "-v", "error", "-nostdin", "-f", "lavfi",
            "-i", "testsrc2=size=160x120:rate=30:duration=0.4",
            "-c:v", "libx264", "-pix_fmt", "yuv420p", str(clip_path),
        ], check=True)
        shutil.copyfile(clip_path, bout_path)

        (sess_dir / "rows.json").write_text(json.dumps([dict(
            id="rep1", session_id=sid, day="2026-12-16", movement="Squat",
            start_sec=0.0, end_sec=0.4, seconds=0.4, clip=f"sessions/{sid}/clips/r00001.mp4",
            clip_start_sec=0.0, clip_end_sec=0.4, core_offset_start=0.0, core_offset_end=0.4,
        )]))
        (sess_dir / "tracking.json").write_text(json.dumps({
            "version": 1,
            "anchors": [dict(t=0.2, box_2d=[100, 100, 900, 500], confidence=0.95)],
        }))
        (sess_dir / "bouts.json").write_text(json.dumps({
            "version": 1,
            "bouts": [dict(
                id="b00001", clip=f"sessions/{sid}/bouts/b00001.mp4",
                start_sec=0.0, end_sec=0.4, clip_start_sec=0.0, clip_end_sec=0.4,
                core_offset_start=0.0, core_offset_end=0.4,
            )],
        }))
        catalog = {sid: dict(session_id=sid, day="2026-12-16", status="ready", sort=1)}

        def fake_detect(_frame):
            return (
                np.array([[16, 12, 80, 108], [100, 12, 150, 108]], dtype=np.float32),
                np.array([0.92, 0.88], dtype=np.float32),
            )

        def fake_pose(_frame, bbox):
            cx = 0.5 * (bbox[0] + bbox[2])
            kpts = np.array([[cx, 20 + i * 4] for i in range(17)], dtype=np.float32)
            scores = np.full((17,), 0.85, dtype=np.float32)
            return kpts, scores

        summary = pose.run_pose_extraction(
            data, catalog,
            include_bouts=True, qa_per_session=1, mask_bystanders=True,
            detect_persons=fake_detect, estimate_pose=fake_pose,
        )
        self.assertEqual(summary, {"sessions": 1, "clips_processed": 1, "bouts_processed": 1, "qa_created": 1})

        pose_idx = json.loads((sess_dir / "pose_index.json").read_text())
        clip_meta = pose_idx["clips"]["rep1"]
        self.assertGreater(clip_meta["target_coverage"], 0.9)
        self.assertAlmostEqual(clip_meta["mean_kpt_score"], 0.85, places=3)
        self.assertEqual(clip_meta["qa_preview"], f"qa_previews/{sid}_r00001.mp4")

        arr = np.load(data / clip_meta["pose_file"])
        self.assertEqual(arr["keypoints_img"].shape[1:], (17, 3))
        self.assertEqual(arr["keypoints_rel"].shape[1:], (17, 3))
        self.assertEqual(arr["keypoints_img"].dtype, np.float32)
        self.assertTrue((data / pose_idx["bouts"]["b00001"]["pose_file"]).is_file())

        qa_file = data / clip_meta["qa_preview"]
        self.assertTrue(qa_file.is_file())
        codec = subprocess.check_output([
            "ffprobe", "-v", "error", "-select_streams", "v:0",
            "-show_entries", "stream=codec_name,pix_fmt", "-of", "csv=p=0", str(qa_file),
        ], text=True).strip()
        self.assertEqual(codec, "h264,yuv420p")

        # R02: changing mask_bystanders regenerates QA without re-running pose extraction;
        # changing mode re-extracts both pose and QA.
        s_same = pose.run_pose_extraction(
            data, catalog,
            include_bouts=True, qa_per_session=1, mask_bystanders=True,
            detect_persons=fake_detect, estimate_pose=fake_pose,
        )
        self.assertEqual((s_same["clips_processed"], s_same["bouts_processed"], s_same["qa_created"]), (0, 0, 0))
        s_qa = pose.run_pose_extraction(
            data, catalog,
            include_bouts=True, qa_per_session=1, mask_bystanders=False,
            detect_persons=fake_detect, estimate_pose=fake_pose,
        )
        self.assertEqual((s_qa["clips_processed"], s_qa["bouts_processed"], s_qa["qa_created"]), (0, 0, 1))
        s_mode = pose.run_pose_extraction(
            data, catalog,
            mode="lightweight", include_bouts=True, qa_per_session=1, mask_bystanders=False,
            detect_persons=fake_detect, estimate_pose=fake_pose,
        )
        self.assertEqual((s_mode["clips_processed"], s_mode["bouts_processed"], s_mode["qa_created"]), (1, 1, 1))

        # N04: core_frames & clip_target_coverage are persisted in .npz and pose_index.json.
        idx_after = json.loads((sess_dir / "pose_index.json").read_text())
        self.assertIn("core_frames", idx_after["clips"]["rep1"])
        self.assertGreaterEqual(idx_after["clips"]["rep1"]["core_frames"], 1)
        arr_n04 = np.load(data / idx_after["clips"]["rep1"]["pose_file"])
        self.assertIn("core_frames", arr_n04)
        self.assertIn("clip_target_coverage", arr_n04)

        # R02: shrinking qa_per_session unlinks unselected QA previews without deleting files on disk.
        clip2_path = sess_dir / "clips/r00002.mp4"
        subprocess.run(["cp", str(sess_dir / "clips/r00001.mp4"), str(clip2_path)], check=True)
        rows2 = json.loads((sess_dir / "rows.json").read_text())
        rows2.append(dict(
            rows2[0], id="rep2", clip=f"sessions/{sid}/clips/r00002.mp4",
        ))
        (sess_dir / "rows.json").write_text(json.dumps(rows2))
        pose.run_pose_extraction(
            data, catalog,
            mode="lightweight", qa_per_session=2, mask_bystanders=False,
            detect_persons=fake_detect, estimate_pose=fake_pose,
        )
        idx_two = json.loads((sess_dir / "pose_index.json").read_text())
        qa_links_two = [v["qa_preview"] for v in idx_two["clips"].values() if v.get("qa_preview")]
        self.assertEqual(len(qa_links_two), 2)
        old_files = [data / rel for rel in qa_links_two]

        # Shrink 2 -> 1 with mask_bystanders=True: only 1 linked, old files still exist on disk.
        pose.run_pose_extraction(
            data, catalog,
            mode="lightweight", qa_per_session=1, mask_bystanders=True,
            detect_persons=fake_detect, estimate_pose=fake_pose,
        )
        idx_one = json.loads((sess_dir / "pose_index.json").read_text())
        qa_links_one = [v["qa_preview"] for v in idx_one["clips"].values() if v.get("qa_preview")]
        self.assertEqual(len(qa_links_one), 1)
        self.assertTrue(all(p.is_file() for p in old_files))

        # Shrink 2 -> 0: all QA links cleared, files remain on disk.
        pose.run_pose_extraction(
            data, catalog,
            mode="lightweight", qa_per_session=0, mask_bystanders=True,
            detect_persons=fake_detect, estimate_pose=fake_pose,
        )
        idx_zero = json.loads((sess_dir / "pose_index.json").read_text())
        qa_links_zero = [v["qa_preview"] for v in idx_zero["clips"].values() if v.get("qa_preview")]
        self.assertEqual(len(qa_links_zero), 0)
        self.assertTrue(all(p.is_file() for p in old_files))
