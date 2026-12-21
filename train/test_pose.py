import json
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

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
        self.assertTrue(clip_meta["qa_preview"].startswith(f"qa_previews/{sid}_r00001_"), clip_meta["qa_preview"])
        self.assertTrue(clip_meta["qa_preview"].endswith(".mp4"), clip_meta["qa_preview"])
        self.assertTrue(clip_meta.get("qa_sha256"))
        old_qa_file = data / clip_meta["qa_preview"]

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
        idx_qa = json.loads((sess_dir / "pose_index.json").read_text())
        self.assertNotEqual(idx_qa["clips"]["rep1"]["qa_preview"], clip_meta["qa_preview"])
        self.assertFalse(old_qa_file.exists())
        self.assertTrue((data / idx_qa["clips"]["rep1"]["qa_preview"]).is_file())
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

        # Shrink 2 -> 1 with mask_bystanders=True: only 1 linked and obsolete old QA files are cleaned up after commit.
        pose.run_pose_extraction(
            data, catalog,
            mode="lightweight", qa_per_session=1, mask_bystanders=True,
            detect_persons=fake_detect, estimate_pose=fake_pose,
        )
        idx_one = json.loads((sess_dir / "pose_index.json").read_text())
        qa_links_one = [v["qa_preview"] for v in idx_one["clips"].values() if v.get("qa_preview")]
        self.assertEqual(len(qa_links_one), 1)
        self.assertTrue((data / qa_links_one[0]).is_file())
        self.assertTrue(all(not p.exists() for p in old_files))

        # Shrink 1 -> 0: all QA links cleared and obsolete file removed after commit.
        pose.run_pose_extraction(
            data, catalog,
            mode="lightweight", qa_per_session=0, mask_bystanders=True,
            detect_persons=fake_detect, estimate_pose=fake_pose,
        )
        idx_zero = json.loads((sess_dir / "pose_index.json").read_text())
        qa_links_zero = [v["qa_preview"] for v in idx_zero["clips"].values() if v.get("qa_preview")]
        self.assertEqual(len(qa_links_zero), 0)
        self.assertFalse((data / qa_links_one[0]).exists())
        self.assertTrue(all(not p.exists() for p in old_files))

    @unittest.skipUnless(shutil.which("ffmpeg") and shutil.which("ffprobe"), "FFmpeg required")
    def test_bout_first_slicing_reuses_bout_pose_and_falls_back_cleanly(self):
        sid = "WOD-20261216-01TESTSLICE0000000000000000"
        data = self.dir / "data"
        sess_dir = data / "sessions" / sid
        (sess_dir / "clips").mkdir(parents=True)
        (sess_dir / "bouts").mkdir(parents=True)

        # Build a 45-frame (1.5s @ 30fps) bout video with solid gray level = 10 + frame_idx * 5
        # so re-cut clips preserve exact frame identity even after H.264 yuv420p encoding.
        bout_path = sess_dir / "bouts/b00001.mp4"
        raw_frames = bytearray()
        for i in range(45):
            val = 10 + i * 5
            raw_frames.extend(bytes([val]) * (160 * 120 * 3))
        subprocess.run([
            "ffmpeg", "-v", "error", "-nostdin",
            "-f", "rawvideo", "-pix_fmt", "bgr24", "-s", "160x120", "-r", "30", "-i", "-",
            "-c:v", "libx264", "-pix_fmt", "yuv420p", "-crf", "16", "-y", str(bout_path),
        ], input=bytes(raw_frames), check=True)

        def cut_frames(out_path: Path, start_f: int, end_f: int):
            subprocess.run([
                "ffmpeg", "-v", "error", "-nostdin", "-i", str(bout_path),
                "-vf", f"trim=start_frame={start_f}:end_frame={end_f},setpts=PTS-STARTPTS",
                "-c:v", "libx264", "-pix_fmt", "yuv420p", "-crf", "16", "-y", str(out_path),
            ], check=True)

        # r1: bout frames 3..17 (10.1..10.6), r2: bout frames 24..38 (10.8..11.3), r3: uncovered (20.0..20.5).
        r1_path = sess_dir / "clips/r00001.mp4"
        r2_path = sess_dir / "clips/r00002.mp4"
        r3_path = sess_dir / "clips/r00003.mp4"
        cut_frames(r1_path, 3, 18)
        cut_frames(r2_path, 24, 39)
        cut_frames(r3_path, 0, 15)

        (sess_dir / "rows.json").write_text(json.dumps([
            dict(
                id="r1", session_id=sid, day="2026-12-16", movement="Squat",
                start_sec=10.2, end_sec=10.5, seconds=0.3, clip=f"sessions/{sid}/clips/r00001.mp4",
                clip_start_sec=10.1, clip_end_sec=10.6, core_offset_start=0.1, core_offset_end=0.4,
                bout_id="b00001",
            ),
            dict(
                id="r2", session_id=sid, day="2026-12-16", movement="Squat",
                start_sec=10.9, end_sec=11.2, seconds=0.3, clip=f"sessions/{sid}/clips/r00002.mp4",
                clip_start_sec=10.8, clip_end_sec=11.3, core_offset_start=0.1, core_offset_end=0.4,
                bout_id="b00001",
            ),
            dict(
                id="r3", session_id=sid, day="2026-12-16", movement="Rest",
                start_sec=20.1, end_sec=20.4, seconds=0.3, clip=f"sessions/{sid}/clips/r00003.mp4",
                clip_start_sec=20.0, clip_end_sec=20.5, core_offset_start=0.1, core_offset_end=0.4,
                bout_id="",
            ),
        ]))
        (sess_dir / "tracking.json").write_text(json.dumps({
            "version": 1,
            "anchors": [
                dict(t=10.5, box_2d=[100, 100, 900, 500], confidence=0.95),
                dict(t=20.2, box_2d=[100, 100, 900, 500], confidence=0.95),
            ],
        }))
        (sess_dir / "bouts.json").write_text(json.dumps({
            "version": 1,
            "bouts": [dict(
                id="b00001", clip=f"sessions/{sid}/bouts/b00001.mp4",
                start_sec=10.0, end_sec=11.5, clip_start_sec=10.0, clip_end_sec=11.5,
                core_offset_start=0.0, core_offset_end=1.5,
            )],
        }))
        catalog = {sid: dict(session_id=sid, day="2026-12-16", status="ready", sort=1)}

        counts = {"detect": 0}

        def fake_detect(_frame):
            counts["detect"] += 1
            return (
                np.array([[16, 12, 80, 108], [100, 12, 150, 108]], dtype=np.float32),
                np.array([0.92, 0.88], dtype=np.float32),
            )

        def fake_pose(frame, bbox):
            frame_num = int(round((float(frame.mean()) - 10.0) / 5.0))
            cx = 0.5 * (bbox[0] + bbox[2])
            kpts = np.array([[cx + frame_num * 0.25, 20 + i * 4] for i in range(17)], dtype=np.float32)
            # Make shoulders (5,6) and hips (11,12) span clearly different horizontal/vertical coords.
            kpts[5] = [cx - 10 + frame_num * 0.25, 35]
            kpts[6] = [cx + 10 + frame_num * 0.25, 35]
            kpts[11] = [cx - 10 + frame_num * 0.25, 65]
            kpts[12] = [cx + 10 + frame_num * 0.25, 65]
            scores = np.full((17,), 0.85, dtype=np.float32)
            return kpts, scores

        summary = pose.run_pose_extraction(
            data, catalog,
            include_bouts=True, qa_per_session=0,
            detect_persons=fake_detect, estimate_pose=fake_pose,
        )
        self.assertEqual(summary, {"sessions": 1, "clips_processed": 3, "bouts_processed": 1, "qa_created": 0})
        # Bout (45 frames) + uncovered Rest clip r3 (15 frames); ZERO detector calls for r1 & r2.
        self.assertEqual(counts["detect"], 60)

        idx = json.loads((sess_dir / "pose_index.json").read_text())
        self.assertEqual(idx["clips"]["r1"].get("sliced_from_bout"), "b00001")
        self.assertEqual(idx["clips"]["r2"].get("sliced_from_bout"), "b00001")
        self.assertNotIn("sliced_from_bout", idx["clips"]["r3"])

        # Compare sliced r1.npz against direct extract_clip_pose on r1.mp4.
        direct_npz = self.dir / "direct_r1.npz"
        anchors = json.loads((sess_dir / "tracking.json").read_text())["anchors"]
        direct_meta = pose.extract_clip_pose(
            r1_path, 10.1, 0.1, 0.4, anchors, direct_npz,
            detect_persons=fake_detect, estimate_pose=fake_pose,
        )
        expected_keys = {
            "keypoints_img", "keypoints_rel", "target_bbox", "target_present",
            "frame_times", "fps", "width", "height", "core_offset_start", "core_offset_end",
            "core_frames", "mean_kpt_score", "target_coverage", "clip_target_coverage", "id_switches",
        }
        with np.load(data / idx["clips"]["r1"]["pose_file"]) as sliced, np.load(direct_npz) as direct:
            self.assertEqual(set(sliced.files), expected_keys)
            self.assertEqual(sliced["keypoints_img"].shape, direct["keypoints_img"].shape)
            self.assertEqual(sliced["keypoints_img"].dtype, np.float32)
            self.assertEqual(sliced["keypoints_rel"].dtype, np.float32)
            np.testing.assert_allclose(sliced["keypoints_img"], direct["keypoints_img"], atol=1e-4)
            np.testing.assert_allclose(sliced["keypoints_rel"], direct["keypoints_rel"], atol=1e-4)
            np.testing.assert_array_equal(sliced["target_present"], direct["target_present"])
            np.testing.assert_allclose(sliced["frame_times"], direct["frame_times"], atol=1e-4)
            self.assertAlmostEqual(float(sliced["target_coverage"]), float(direct["target_coverage"]), places=4)
            self.assertEqual(int(sliced["core_frames"]), direct_meta["core_frames"])
        self.assertEqual(idx["clips"]["r1"]["core_frames"], direct_meta["core_frames"])

        # Re-running without --force is a 0-work no-op.
        counts["detect"] = 0
        s_noop = pose.run_pose_extraction(
            data, catalog,
            include_bouts=True, qa_per_session=0,
            detect_persons=fake_detect, estimate_pose=fake_pose,
        )
        self.assertEqual((s_noop["clips_processed"], s_noop["bouts_processed"], s_noop["qa_created"]), (0, 0, 0))
        self.assertEqual(counts["detect"], 0)

        # Running --force WITHOUT --include-bouts must NOT reuse old bout cache.
        counts["detect"] = 0
        s_force = pose.run_pose_extraction(
            data, catalog,
            include_bouts=False, qa_per_session=0, force=True,
            detect_persons=fake_detect, estimate_pose=fake_pose,
        )
        self.assertEqual((s_force["clips_processed"], s_force["bouts_processed"], s_force["qa_created"]), (3, 0, 0))
        self.assertEqual(counts["detect"], 45)
        idx_force = json.loads((sess_dir / "pose_index.json").read_text())
        for rid in ("r1", "r2", "r3"):
            self.assertNotIn("sliced_from_bout", idx_force["clips"][rid])

    @unittest.skipUnless(shutil.which("ffmpeg") and shutil.which("ffprobe"), "FFmpeg required")
    def test_fast_stride_and_det_propagation_and_monotonic_cache(self):
        sid = "WOD-20261216-01TESTFAST00000000000000000"
        data = self.dir / "data"
        sess_dir = data / "sessions" / sid
        (sess_dir / "clips").mkdir(parents=True)
        (sess_dir / "bouts").mkdir(parents=True)

        bout_path = sess_dir / "bouts/b00001.mp4"
        r1_path = sess_dir / "clips/r00001.mp4"
        subprocess.run([
            "ffmpeg", "-v", "error", "-nostdin", "-f", "lavfi",
            "-i", "testsrc2=size=160x120:rate=30:duration=2.0",
            "-c:v", "libx264", "-pix_fmt", "yuv420p", "-y", str(bout_path),
        ], check=True)
        subprocess.run([
            "ffmpeg", "-v", "error", "-nostdin", "-i", str(bout_path),
            "-vf", "trim=start_frame=6:end_frame=36,setpts=PTS-STARTPTS",
            "-c:v", "libx264", "-pix_fmt", "yuv420p", "-y", str(r1_path),
        ], check=True)
        (sess_dir / "rows.json").write_text(json.dumps([
            dict(
                id="r1", session_id=sid, day="2026-12-16", movement="Squat",
                start_sec=0.3, end_sec=1.1, seconds=0.8, clip=f"sessions/{sid}/clips/r00001.mp4",
                clip_start_sec=0.2, clip_end_sec=1.2, core_offset_start=0.1, core_offset_end=0.9,
                bout_id="b00001",
            ),
        ]))
        (sess_dir / "tracking.json").write_text(json.dumps({
            "version": 1,
            "anchors": [dict(t=0.0, box_2d=[100, 100, 900, 500], confidence=0.95)],
        }))
        (sess_dir / "bouts.json").write_text(json.dumps({
            "version": 1,
            "bouts": [dict(
                id="b00001", clip=f"sessions/{sid}/bouts/b00001.mp4",
                start_sec=0.0, end_sec=2.0, clip_start_sec=0.0, clip_end_sec=2.0,
                core_offset_start=0.0, core_offset_end=2.0,
            )],
        }))
        catalog = {sid: dict(session_id=sid, day="2026-12-16", status="ready", sort=1)}

        calls = {"detect": 0, "pose": 0, "drop_on_step": None}

        def fake_detect(_frame):
            calls["detect"] += 1
            return (
                np.array([[16, 12, 80, 108], [100, 12, 150, 108]], dtype=np.float32),
                np.array([0.92, 0.88], dtype=np.float32),
            )

        def fake_pose(_frame, bbox):
            calls["pose"] += 1
            step = calls["pose"]
            cx = 0.5 * (bbox[0] + bbox[2])
            kpts = np.array([[cx, 20 + i * 4] for i in range(17)], dtype=np.float32)
            kpts[5] = [cx - 12, 35]
            kpts[6] = [cx + 12, 35]
            kpts[11] = [cx - 12, 65]
            kpts[12] = [cx + 12, 65]
            sc_val = 0.1 if (calls["drop_on_step"] is not None and step == calls["drop_on_step"]) else 0.85
            return kpts, np.full((17,), sc_val, dtype=np.float32)

        # 1. Fast mode (frame_stride=2, det_stride=3) -> 30 frames @ 15fps, far fewer detects.
        s_fast = pose.run_pose_extraction(
            data, catalog,
            include_bouts=True, qa_per_session=0, frame_stride=2, det_stride=3,
            detect_persons=fake_detect, estimate_pose=fake_pose,
        )
        self.assertEqual((s_fast["clips_processed"], s_fast["bouts_processed"]), (1, 1))
        self.assertLessEqual(calls["detect"], 15)
        self.assertEqual(calls["pose"], 30)
        idx_fast = json.loads((sess_dir / "pose_index.json").read_text())
        self.assertEqual(idx_fast["bouts"]["b00001"]["pose_sig"].get("frame_stride"), 2)
        self.assertEqual(idx_fast["bouts"]["b00001"]["pose_sig"].get("det_stride"), 3)
        self.assertEqual(idx_fast["clips"]["r1"].get("sliced_from_bout"), "b00001")
        with np.load(data / idx_fast["bouts"]["b00001"]["pose_file"]) as npz:
            self.assertEqual(len(npz["frame_times"]), 30)
            self.assertAlmostEqual(float(npz["fps"]), 15.0, places=2)
            np.testing.assert_allclose(np.diff(npz["frame_times"]), 2.0 / 30.0, atol=1e-4)

        # 2. Re-run same fast settings -> 0-work cache hit.
        calls["detect"] = calls["pose"] = 0
        s_hit = pose.run_pose_extraction(
            data, catalog,
            include_bouts=True, qa_per_session=0, frame_stride=2, det_stride=3,
            detect_persons=fake_detect, estimate_pose=fake_pose,
        )
        self.assertEqual((s_hit["clips_processed"], s_hit["bouts_processed"]), (0, 0))
        self.assertEqual(calls["detect"], 0)

        # 3. Higher precision (1, 1) without --force upgrades automatically.
        calls["detect"] = calls["pose"] = 0
        s_full = pose.run_pose_extraction(
            data, catalog,
            include_bouts=True, qa_per_session=0, frame_stride=1, det_stride=1,
            detect_persons=fake_detect, estimate_pose=fake_pose,
        )
        self.assertEqual((s_full["clips_processed"], s_full["bouts_processed"]), (1, 1))
        self.assertEqual(calls["detect"], 60)
        idx_full = json.loads((sess_dir / "pose_index.json").read_text())
        self.assertNotIn("frame_stride", idx_full["bouts"]["b00001"]["pose_sig"])
        self.assertNotIn("det_stride", idx_full["bouts"]["b00001"]["pose_sig"])

        # 4. Re-running fast (2, 3) after (1, 1) keeps existing 30fps cache (0-work no-op).
        calls["detect"] = calls["pose"] = 0
        s_keep = pose.run_pose_extraction(
            data, catalog,
            include_bouts=True, qa_per_session=0, frame_stride=2, det_stride=3,
            detect_persons=fake_detect, estimate_pose=fake_pose,
        )
        self.assertEqual((s_keep["clips_processed"], s_keep["bouts_processed"]), (0, 0))
        self.assertEqual(calls["detect"], 0)

        # 5. Low confidence during a propagated frame (step=4, t=0.267s, past 0.15s anchor window) triggers immediate detector fallback.
        calls["detect"] = calls["pose"] = 0
        calls["drop_on_step"] = 5
        anchors = json.loads((sess_dir / "tracking.json").read_text())["anchors"]
        pose.extract_clip_pose(
            bout_path, 0.0, 0.0, 2.0, anchors, None,
            detect_persons=fake_detect, estimate_pose=fake_pose,
            frame_stride=2, det_stride=3,
        )
        det_with_drop = calls["detect"]
        calls["detect"] = calls["pose"] = 0
        calls["drop_on_step"] = None
        pose.extract_clip_pose(
            bout_path, 0.0, 0.0, 2.0, anchors, None,
            detect_persons=fake_detect, estimate_pose=fake_pose,
            frame_stride=2, det_stride=3,
        )
        det_no_drop = calls["detect"]
        self.assertEqual(det_with_drop, det_no_drop + 1)

    @unittest.skipUnless(shutil.which("ffmpeg") and shutil.which("ffprobe"), "FFmpeg required")
    def test_d06_reconciles_legacy_core_stats_and_detects_custom_onnx_replacement(self):
        sid = "WOD-20261216-01TESTD060000000000000000000"
        data = self.dir / "data"
        sess_dir = data / "sessions" / sid
        (sess_dir / "clips").mkdir(parents=True)
        (sess_dir / "poses").mkdir(parents=True)

        clip_path = sess_dir / "clips/r00001.mp4"
        subprocess.run([
            "ffmpeg", "-v", "error", "-nostdin", "-f", "lavfi",
            "-i", "testsrc2=size=160x120:rate=30:duration=0.4",
            "-c:v", "libx264", "-pix_fmt", "yuv420p", "-y", str(clip_path),
        ], check=True)
        (sess_dir / "rows.json").write_text(json.dumps([dict(
            id="r1", session_id=sid, day="2026-12-16", movement="Squat",
            start_sec=1.5, end_sec=3.5, seconds=2.0, clip=f"sessions/{sid}/clips/r00001.mp4",
            clip_start_sec=0.0, clip_end_sec=5.0, core_offset_start=1.5, core_offset_end=3.5,
        )]))
        (sess_dir / "tracking.json").write_text(json.dumps({"version": 1, "anchors": []}))

        # Build legacy .npz where padding [0,1.5) & [3.5,5.0) is 100% present (clip_cov=0.60) and core [1.5,3.5) is 0%.
        ft = np.arange(0, 150, dtype=np.float32) / 30.0
        pres = (ft < 1.5 - 1e-6) | (ft >= 3.5 - 1e-6)
        kp_img = np.zeros((150, 17, 3), dtype=np.float32)
        kp_img[pres, :, 2] = 0.8
        pose_rel = f"sessions/{sid}/poses/r00001.npz"
        np.savez_compressed(
            data / pose_rel,
            keypoints_img=kp_img,
            keypoints_rel=kp_img,
            target_bbox=np.zeros((150, 4), dtype=np.float32),
            target_present=pres,
            frame_times=ft,
            fps=np.float32(30.0),
            width=np.int32(160),
            height=np.int32(120),
            core_offset_start=np.float32(1.5),
            core_offset_end=np.float32(3.5),
            target_coverage=np.float32(0.6),
        )

        spec = pose.DEFAULT_MODELS["balanced"]
        (sess_dir / "pose_index.json").write_text(json.dumps({
            "version": 1, "mode": "balanced", "device": "mock",
            "clips": {
                "r1": {
                    "pose_file": pose_rel,
                    "frames": 150,
                    "target_coverage": 0.6,
                    "pose_sig": {
                        "pose_version": pose.POSE_SCHEMA_VERSION,
                        "mode": "balanced",
                        "det_model": spec["det"],
                        "pose_model": spec["pose"],
                    },
                },
            },
            "bouts": {},
        }))
        catalog = {sid: dict(session_id=sid, day="2026-12-16", status="ready", sort=1)}

        def fake_detect(_frame):
            return (
                np.array([[16, 12, 80, 108]], dtype=np.float32),
                np.array([0.92], dtype=np.float32),
            )

        def fake_pose(_frame, bbox):
            cx = 0.5 * (bbox[0] + bbox[2])
            return np.array([[cx, 20 + i * 4] for i in range(17)], dtype=np.float32), np.full((17,), 0.85, dtype=np.float32)

        # 1. Cache hit must backfill core_frames, target_coverage=0.0, clip_target_coverage=0.6 without re-extracting.
        s_bf = pose.run_pose_extraction(
            data, catalog, qa_per_session=0,
            detect_persons=fake_detect, estimate_pose=fake_pose,
        )
        self.assertEqual(s_bf["clips_processed"], 0)
        idx_bf = json.loads((sess_dir / "pose_index.json").read_text())
        self.assertEqual(idx_bf["clips"]["r1"]["target_coverage"], 0.0)
        self.assertEqual(idx_bf["clips"]["r1"]["clip_target_coverage"], 0.6)
        self.assertEqual(idx_bf["clips"]["r1"]["core_frames"], 60)

        # 2. Replacing a custom local --det-model ONNX file at the same path invalidates cache via sha256.
        custom_det = self.dir / "custom_yolox.onnx"
        custom_det.write_bytes(b"model-v1")
        s_v1 = pose.run_pose_extraction(
            data, catalog, qa_per_session=0, det_model=str(custom_det),
            detect_persons=fake_detect, estimate_pose=fake_pose,
        )
        self.assertEqual(s_v1["clips_processed"], 1)
        idx_v1 = json.loads((sess_dir / "pose_index.json").read_text())
        sha_v1 = idx_v1["clips"]["r1"]["pose_sig"].get("det_model_sha256")
        self.assertTrue(sha_v1)

        s_v1_hit = pose.run_pose_extraction(
            data, catalog, qa_per_session=0, det_model=str(custom_det),
            detect_persons=fake_detect, estimate_pose=fake_pose,
        )
        self.assertEqual(s_v1_hit["clips_processed"], 0)

        custom_det.write_bytes(b"model-v2-different-bytes")
        s_v2 = pose.run_pose_extraction(
            data, catalog, qa_per_session=0, det_model=str(custom_det),
            detect_persons=fake_detect, estimate_pose=fake_pose,
        )
        self.assertEqual(s_v2["clips_processed"], 1)
        idx_v2 = json.loads((sess_dir / "pose_index.json").read_text())
        self.assertNotEqual(idx_v2["clips"]["r1"]["pose_sig"].get("det_model_sha256"), sha_v1)

    @unittest.skipUnless(shutil.which("ffmpeg") and shutil.which("ffprobe"), "FFmpeg required")
    def test_e01_qa_preview_matches_bout_sliced_target_and_regenerates_on_npz_change(self):
        sid = "WOD-20261216-01TESTE010000000000000000000"
        data = self.dir / "data"
        sess_dir = data / "sessions" / sid
        (sess_dir / "clips").mkdir(parents=True)
        (sess_dir / "bouts").mkdir(parents=True)

        bout_path = sess_dir / "bouts/b00001.mp4"
        clip_path = sess_dir / "clips/r00001.mp4"
        subprocess.run([
            "ffmpeg", "-v", "error", "-nostdin", "-f", "lavfi",
            "-i", "testsrc2=size=200x120:rate=30:duration=12",
            "-c:v", "libx264", "-pix_fmt", "yuv420p", "-y", str(bout_path),
        ], check=True)
        subprocess.run([
            "ffmpeg", "-v", "error", "-nostdin", "-ss", "8", "-t", "4",
            "-i", str(bout_path),
            "-c:v", "libx264", "-pix_fmt", "yuv420p", "-y", str(clip_path),
        ], check=True)

        # Anchor at t=0.5s identifies person A on the left (x=12..36).
        (sess_dir / "tracking.json").write_text(json.dumps({
            "version": 1,
            "anchors": [{"t": 0.5, "box_2d": [167, 60, 833, 180], "confidence": 0.95}],
        }))
        (sess_dir / "bouts.json").write_text(json.dumps({
            "version": 1,
            "bouts": [dict(
                id="b00001", clip=f"sessions/{sid}/bouts/b00001.mp4",
                start_sec=0.0, end_sec=12.0, clip_start_sec=0.0, clip_end_sec=12.0,
                core_offset_start=0.0, core_offset_end=12.0,
            )],
        }))
        (sess_dir / "rows.json").write_text(json.dumps([dict(
            id="r1", session_id=sid, day="2026-12-16", movement="Squat", bout_id="b00001",
            start_sec=8.5, end_sec=11.5, seconds=3.0, clip=f"sessions/{sid}/clips/r00001.mp4",
            clip_start_sec=8.0, clip_end_sec=12.0, core_offset_start=0.5, core_offset_end=3.5,
        )]))
        catalog = {sid: dict(session_id=sid, day="2026-12-16", status="ready", sort=1)}

        box_a = np.array([12.0, 20.0, 36.0, 100.0], dtype=np.float32)   # x center = 24
        box_b = np.array([138.0, 20.0, 162.0, 100.0], dtype=np.float32) # x center = 150
        det_calls = {"n": 0}

        def fake_detect(_frame):
            idx = det_calls["n"]
            det_calls["n"] += 1
            # For bout extraction, A is visible from start; during 8.0..8.2s only B is visible to trigger standalone drift.
            t_est = (idx % 360) / 30.0
            if 8.0 <= t_est < 8.2:
                return np.stack([box_b], axis=0), np.array([0.92], dtype=np.float32)
            return np.stack([box_a, box_b], axis=0), np.array([0.92, 0.92], dtype=np.float32)

        def fake_pose(_frame, bbox):
            cx = 0.5 * (bbox[0] + bbox[2])
            return np.array([[cx, 25 + i * 4] for i in range(17)], dtype=np.float32), np.full((17,), 0.9, dtype=np.float32)

        orig_annotate = pose._annotate_frame

        for label, f_stride, d_stride in (("normal", 1, 1), ("fast", 2, 3)):
            det_calls["n"] = 0
            seen_targets = []

            def spy_annotate(frame, det_boxes, target_box, target_id, anchor_box, kpts_xy, kpts_score, lbl, t_local, mask_bystanders):
                if 1.5 <= t_local <= 2.5 and target_box is not None:
                    seen_targets.append(float(0.5 * (target_box[0] + target_box[2])))
                return orig_annotate(frame, det_boxes, target_box, target_id, anchor_box, kpts_xy, kpts_score, lbl, t_local, mask_bystanders)

            with patch.object(pose, "_annotate_frame", side_effect=spy_annotate):
                pose.run_pose_extraction(
                    data, catalog,
                    include_bouts=True, qa_per_session=1, mask_bystanders=True,
                    force=True, frame_stride=f_stride, det_stride=d_stride,
                    detect_persons=fake_detect, estimate_pose=fake_pose,
                )
            self.assertGreaterEqual(len(seen_targets), 10, msg=label)
            self.assertTrue(all(abs(cx - 24.0) < 5.0 for cx in seen_targets), msg=f"{label}: {seen_targets[:5]}")

        idx_before = json.loads((sess_dir / "pose_index.json").read_text())
        sha_before = idx_before["clips"]["r1"]["qa_sig"]["pose_sha256"]
        self.assertTrue(sha_before)
        # Mutating the saved clip .npz invalidates qa_sig and forces QA regeneration.
        clip_npz = data / idx_before["clips"]["r1"]["pose_file"]
        with np.load(clip_npz) as z:
            payload = {k: z[k] for k in z.files}
        payload["target_bbox"] = payload["target_bbox"].copy()
        payload["target_bbox"][:, 0] += 1.0
        np.savez_compressed(clip_npz, **payload)
        det_calls["n"] = 0
        s_regen = pose.run_pose_extraction(
            data, catalog,
            include_bouts=True, qa_per_session=1, mask_bystanders=True,
            frame_stride=2, det_stride=3,
            detect_persons=fake_detect, estimate_pose=fake_pose,
        )
        self.assertEqual(s_regen["qa_created"], 1)
        idx_after = json.loads((sess_dir / "pose_index.json").read_text())
        self.assertNotEqual(idx_after["clips"]["r1"]["qa_sig"]["pose_sha256"], sha_before)

    @unittest.skipUnless(shutil.which("ffmpeg") and shutil.which("ffprobe"), "FFmpeg required")
    def test_e05_force_without_include_bouts_preserves_bout_pose_index(self):
        sid = "WOD-20261216-01TESTE050000000000000000000"
        data = self.dir / "data"
        sess_dir = data / "sessions" / sid
        (sess_dir / "clips").mkdir(parents=True)
        (sess_dir / "bouts").mkdir(parents=True)

        bout_path = sess_dir / "bouts/b00001.mp4"
        clip_path = sess_dir / "clips/r00001.mp4"
        for p in (bout_path, clip_path):
            subprocess.run([
                "ffmpeg", "-v", "error", "-nostdin", "-f", "lavfi",
                "-i", "testsrc2=size=160x120:rate=30:duration=1",
                "-c:v", "libx264", "-pix_fmt", "yuv420p", "-y", str(p),
            ], check=True)
        (sess_dir / "tracking.json").write_text(json.dumps({"version": 1, "anchors": []}))
        (sess_dir / "bouts.json").write_text(json.dumps({
            "version": 1,
            "bouts": [dict(
                id="b00001", clip=f"sessions/{sid}/bouts/b00001.mp4",
                start_sec=0.0, end_sec=1.0, clip_start_sec=0.0, clip_end_sec=1.0,
                core_offset_start=0.0, core_offset_end=1.0,
            )],
        }))
        (sess_dir / "rows.json").write_text(json.dumps([dict(
            id="r1", session_id=sid, day="2026-12-16", movement="Squat", bout_id="b00001",
            start_sec=0.0, end_sec=1.0, seconds=1.0, clip=f"sessions/{sid}/clips/r00001.mp4",
            clip_start_sec=0.0, clip_end_sec=1.0, core_offset_start=0.0, core_offset_end=1.0,
        )]))
        catalog = {sid: dict(session_id=sid, day="2026-12-16", status="ready", sort=1)}

        def fake_detect(_frame):
            return np.array([[16, 12, 80, 108]], dtype=np.float32), np.array([0.92], dtype=np.float32)

        def fake_pose(_frame, bbox):
            cx = 0.5 * (bbox[0] + bbox[2])
            return np.array([[cx, 20 + i * 4] for i in range(17)], dtype=np.float32), np.full((17,), 0.85, dtype=np.float32)

        pose.run_pose_extraction(
            data, catalog, include_bouts=True, qa_per_session=0,
            detect_persons=fake_detect, estimate_pose=fake_pose,
        )
        idx1 = json.loads((sess_dir / "pose_index.json").read_text())
        self.assertEqual(list(idx1["bouts"]), ["b00001"])

        pose.run_pose_extraction(
            data, catalog, include_bouts=False, force=True, qa_per_session=0,
            detect_persons=fake_detect, estimate_pose=fake_pose,
        )
        idx2 = json.loads((sess_dir / "pose_index.json").read_text())
        self.assertEqual(list(idx2["bouts"]), ["b00001"])
        self.assertNotIn("sliced_from_bout", idx2["clips"]["r1"])

    @unittest.skipUnless(shutil.which("ffmpeg") and shutil.which("ffprobe"), "FFmpeg required")
    def test_f02_qa_failure_on_second_clip_preserves_first_blurred_preview_and_index(self):
        sid = "WOD-20261216-01TESTF020000000000000000000"
        data = self.dir / "data"
        sess_dir = data / "sessions" / sid
        (sess_dir / "clips").mkdir(parents=True)
        for name in ("r00001.mp4", "r00002.mp4"):
            subprocess.run([
                "ffmpeg", "-v", "error", "-nostdin", "-f", "lavfi",
                "-i", "testsrc2=size=160x120:rate=30:duration=1",
                "-c:v", "libx264", "-pix_fmt", "yuv420p", "-y", str(sess_dir / "clips" / name),
            ], check=True)
        (sess_dir / "tracking.json").write_text(json.dumps({"version": 1, "anchors": []}))
        (sess_dir / "rows.json").write_text(json.dumps([
            dict(id="r1", session_id=sid, day="2026-12-16", movement="Squat",
                 start_sec=0.0, end_sec=1.0, seconds=1.0, clip=f"sessions/{sid}/clips/r00001.mp4",
                 clip_start_sec=0.0, clip_end_sec=1.0, core_offset_start=0.0, core_offset_end=1.0),
            dict(id="r2", session_id=sid, day="2026-12-16", movement="Deadlift",
                 start_sec=2.0, end_sec=3.0, seconds=1.0, clip=f"sessions/{sid}/clips/r00002.mp4",
                 clip_start_sec=2.0, clip_end_sec=3.0, core_offset_start=0.0, core_offset_end=1.0),
        ]))
        catalog = {sid: dict(session_id=sid, day="2026-12-16", status="ready", sort=1)}

        def ok_detect(_frame):
            return np.array([[16, 12, 80, 108], [100, 12, 150, 108]], dtype=np.float32), np.array([0.92, 0.85], dtype=np.float32)

        def ok_pose(_frame, bbox):
            cx = 0.5 * (bbox[0] + bbox[2])
            return np.array([[cx, 20 + i * 4] for i in range(17)], dtype=np.float32), np.full((17,), 0.85, dtype=np.float32)

        s1 = pose.run_pose_extraction(
            data, catalog, qa_per_session=2, mask_bystanders=True,
            detect_persons=ok_detect, estimate_pose=ok_pose,
        )
        self.assertEqual(s1["qa_created"], 2)
        idx_before_raw = (sess_dir / "pose_index.json").read_text()
        idx_before = json.loads(idx_before_raw)
        qa1_rel = idx_before["clips"]["r1"]["qa_preview"]
        qa2_rel = idx_before["clips"]["r2"]["qa_preview"]
        qa1_bytes = (data / qa1_rel).read_bytes()
        qa2_bytes = (data / qa2_rel).read_bytes()
        existing_qa_files = sorted(p.name for p in (data / "qa_previews").iterdir())

        # Re-run with mask_bystanders=False and crash on frame 11 of the 2nd QA clip (call #41: 30 + 11).
        det_calls = {"n": 0}
        def crash_on_second_clip(_frame):
            det_calls["n"] += 1
            if det_calls["n"] == 41:
                raise RuntimeError("injected detector failure")
            return ok_detect(_frame)

        with self.assertRaisesRegex(RuntimeError, "injected detector failure"):
            pose.run_pose_extraction(
                data, catalog, qa_per_session=2, mask_bystanders=False,
                detect_persons=crash_on_second_clip, estimate_pose=ok_pose,
            )

        self.assertEqual((sess_dir / "pose_index.json").read_text(), idx_before_raw)
        self.assertEqual((data / qa1_rel).read_bytes(), qa1_bytes)
        self.assertEqual((data / qa2_rel).read_bytes(), qa2_bytes)
        self.assertEqual(sorted(p.name for p in (data / "qa_previews").iterdir()), existing_qa_files)

        # Re-running with mask_bystanders=True hits cache intact.
        s_hit = pose.run_pose_extraction(
            data, catalog, qa_per_session=2, mask_bystanders=True,
            detect_persons=ok_detect, estimate_pose=ok_pose,
        )
        self.assertEqual(s_hit["qa_created"], 0)

        # Tampering the cached QA file breaks qa_sha256 check and triggers regeneration.
        (data / qa1_rel).write_bytes(qa1_bytes + b"tamper")
        s_repair = pose.run_pose_extraction(
            data, catalog, qa_per_session=2, mask_bystanders=True,
            detect_persons=ok_detect, estimate_pose=ok_pose,
        )
        self.assertEqual(s_repair["qa_created"], 1)
        idx_rep = json.loads((sess_dir / "pose_index.json").read_text())
        self.assertEqual(idx_rep["clips"]["r1"]["qa_sha256"], idx_before["clips"]["r1"]["qa_sha256"])

    @unittest.skipUnless(shutil.which("ffmpeg") and shutil.which("ffprobe"), "FFmpeg required")
    def test_f05_one_frame_clip_skipped_from_qa_without_aborting_session(self):
        sid = "WOD-20261216-01TESTF050000000000000000000"
        data = self.dir / "data"
        sess_dir = data / "sessions" / sid
        (sess_dir / "clips").mkdir(parents=True)
        subprocess.run([
            "ffmpeg", "-v", "error", "-nostdin", "-f", "lavfi",
            "-i", "testsrc2=size=160x120:rate=30:duration=1",
            "-frames:v", "1",
            "-c:v", "libx264", "-pix_fmt", "yuv420p", "-y", str(sess_dir / "clips/r00001.mp4"),
        ], check=True)
        subprocess.run([
            "ffmpeg", "-v", "error", "-nostdin", "-f", "lavfi",
            "-i", "testsrc2=size=160x120:rate=30:duration=1",
            "-c:v", "libx264", "-pix_fmt", "yuv420p", "-y", str(sess_dir / "clips/r00002.mp4"),
        ], check=True)
        (sess_dir / "tracking.json").write_text(json.dumps({"version": 1, "anchors": []}))
        (sess_dir / "rows.json").write_text(json.dumps([
            dict(id="r1", session_id=sid, day="2026-12-16", movement="Squat",
                 start_sec=0.0, end_sec=0.03, seconds=0.03, clip=f"sessions/{sid}/clips/r00001.mp4",
                 clip_start_sec=0.0, clip_end_sec=0.03, core_offset_start=0.0, core_offset_end=0.03),
            dict(id="r2", session_id=sid, day="2026-12-16", movement="Deadlift",
                 start_sec=2.0, end_sec=3.0, seconds=1.0, clip=f"sessions/{sid}/clips/r00002.mp4",
                 clip_start_sec=2.0, clip_end_sec=3.0, core_offset_start=0.0, core_offset_end=1.0),
        ]))
        catalog = {sid: dict(session_id=sid, day="2026-12-16", status="ready", sort=1)}

        def ok_detect(_frame):
            return np.array([[16, 12, 80, 108]], dtype=np.float32), np.array([0.92], dtype=np.float32)

        def ok_pose(_frame, bbox):
            cx = 0.5 * (bbox[0] + bbox[2])
            return np.array([[cx, 20 + i * 4] for i in range(17)], dtype=np.float32), np.full((17,), 0.85, dtype=np.float32)

        summary = pose.run_pose_extraction(
            data, catalog, qa_per_session=2,
            detect_persons=ok_detect, estimate_pose=ok_pose,
        )
        self.assertEqual(summary["clips_processed"], 2)
        self.assertEqual(summary["qa_created"], 1)
        idx = json.loads((sess_dir / "pose_index.json").read_text())
        self.assertEqual(idx["clips"]["r1"]["qa_preview"], "")
        self.assertTrue(idx["clips"]["r2"]["qa_preview"])
        self.assertFalse(idx["clips"]["r1"]["core_span_valid"])
        self.assertTrue(idx["clips"]["r2"]["core_span_valid"])

    @unittest.skipUnless(shutil.which("ffmpeg") and shutil.which("ffprobe"), "FFmpeg required")
    def test_f06_session_ids_filter_preserves_other_session_qa_links(self):
        data = self.dir / "data"
        s1 = "WOD-20261215-01TESTF060000000000000000001"
        s2 = "WOD-20261216-01TESTF060000000000000000002"
        catalog = {}
        for i, sid in enumerate((s1, s2), 1):
            sess_dir = data / "sessions" / sid
            (sess_dir / "clips").mkdir(parents=True)
            subprocess.run([
                "ffmpeg", "-v", "error", "-nostdin", "-f", "lavfi",
                "-i", "testsrc2=size=160x120:rate=30:duration=1",
                "-c:v", "libx264", "-pix_fmt", "yuv420p", "-y", str(sess_dir / "clips/r00001.mp4"),
            ], check=True)
            (sess_dir / "tracking.json").write_text(json.dumps({"version": 1, "anchors": []}))
            (sess_dir / "rows.json").write_text(json.dumps([
                dict(id=f"r{i}", session_id=sid, day=f"2026-12-1{4 + i}", movement="Squat",
                     start_sec=0.0, end_sec=1.0, seconds=1.0, clip=f"sessions/{sid}/clips/r00001.mp4",
                     clip_start_sec=0.0, clip_end_sec=1.0, core_offset_start=0.0, core_offset_end=1.0),
            ]))
            catalog[sid] = dict(session_id=sid, day=f"2026-12-1{4 + i}", status="ready", sort=i)

        def ok_detect(_frame):
            return np.array([[16, 12, 80, 108]], dtype=np.float32), np.array([0.92], dtype=np.float32)

        def ok_pose(_frame, bbox):
            cx = 0.5 * (bbox[0] + bbox[2])
            return np.array([[cx, 20 + i * 4] for i in range(17)], dtype=np.float32), np.full((17,), 0.85, dtype=np.float32)

        pose.run_pose_extraction(data, catalog, session_ids=[s1], qa_per_session=1, detect_persons=ok_detect, estimate_pose=ok_pose)
        s1_qa_before = json.loads((data / "sessions" / s1 / "pose_index.json").read_text())["clips"]["r1"]["qa_preview"]
        self.assertTrue(s1_qa_before)

        pose.run_pose_extraction(data, catalog, session_ids=[s2], qa_per_session=0, detect_persons=ok_detect, estimate_pose=ok_pose)
        s1_qa_after = json.loads((data / "sessions" / s1 / "pose_index.json").read_text())["clips"]["r1"]["qa_preview"]
        self.assertEqual(s1_qa_after, s1_qa_before)
        s2_qa = json.loads((data / "sessions" / s2 / "pose_index.json").read_text())["clips"]["r2"]["qa_preview"]
        self.assertEqual(s2_qa, "")
