import json
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest

from features import (
    ACC, _acceleration, _chest, _padded_bounds, bout_spans, events,
    extract, extract_bouts, match_confirmation, pause_boundaries, rest_events,
    tracking_anchors,
)


class MotionFeatures(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.folder = Path(tmp.name)
        self.sensor = self.folder / "sensor.ndjson"
        self.segment = dict(start_secs=10, end_secs=12, media_start_secs=1, media_end_secs=2)

    def test_complete_media_reps_only(self):
        rep = dict(start_secs=2, end_secs=3, movement="Burpee", unit="reps", complete=True)
        exercise = dict(activity="exercise", rep_events=[
            rep, dict(rep, movement="BURPEE"), dict(rep, start_secs=2.1),
            dict(rep, start_secs=1, end_secs=2), dict(rep, start_secs=-1),
            dict(rep, end_secs=float("inf")), dict(rep, start_secs=False),
            dict(rep, start_secs=0, end_secs=0.5, complete=False),
            dict(rep, start_secs=0, unit="seconds"), dict(rep, start_secs=0, movement=" "),
        ])
        rest = dict(activity="rest", rep_events=[dict(rep, start_secs=0)])
        progress = dict(clock="media", intervals=[exercise, rest])
        self.assertEqual(events(progress), [(1., 2., "Burpee"), (2., 3., "Burpee")])
        self.assertEqual(events(dict(progress, clock="capture")), [])
        self.assertEqual(events(None), [])

    def write_sensor(self):
        data = [
            dict(k="meta", clock_source="capture_clock"),
            dict(k="acc", t=10000, dt=20, v=[[1, 2, 3]] * 100, stream_id=1),
            dict(k="end", t=11500, pause_intervals=[dict(start_offset_ms=10500, end_offset_ms=10700)]),
        ]
        self.sensor.write_text("".join(json.dumps(x) + "\n" for x in data))

    def test_capture_conversion_with_pauses_and_footer_cutoff(self):
        self.write_sensor()
        ts, pts = _acceleration(self.sensor, [self.segment])
        self.assertEqual(len(pts), 65)
        self.assertAlmostEqual(ts[-1], 1.74)
        self.assertEqual(list(_chest(ts, pts, 1, 1.25).values()), [1, 2, 3, 0, 0, 0, 0])
        self.assertEqual(_chest(ts, pts, 1.25, 1.35), dict.fromkeys(ACC))
        self.assertEqual(_chest(ts, pts, 1.5, 2), dict.fromkeys(ACC))

    def test_missing_or_ambiguous_mapping(self):
        self.write_sensor()
        self.assertEqual(_acceleration(self.sensor, [self.segment, {"start_secs": 13}]),
                         _acceleration(self.sensor, [self.segment]))
        with self.assertRaises(ValueError):
            _acceleration(self.sensor, [])
        with self.assertRaises(ValueError):
            _acceleration(self.sensor, [self.segment, dict(self.segment, start_secs=11)])

    @unittest.skipUnless(shutil.which("ffprobe") and shutil.which("ffmpeg"), "FFmpeg needed")
    def test_short_rep_muted_clip_bad_sensor_and_out_of_range_rep(self):
        video = self.folder / "input.mp4"
        subprocess.run(["ffmpeg", "-v", "error", "-nostdin", "-f", "lavfi", "-i",
                        "testsrc2=size=96x128:rate=30:duration=1", "-f", "lavfi", "-i",
                        "sine=duration=1", "-c:v", "libx264", "-c:a", "aac", str(video)], check=True)
        self.write_sensor()
        reps = [(0., .3, "Jump Rope"), (.8, 1.5, "Jump Rope")]
        rows, warnings = extract(video, self.sensor, [], reps, self.folder)
        self.assertEqual(len(warnings), 2)
        self.assertEqual(len(rows), 1)
        row = rows[0]
        self.assertEqual(row["id"], "r00001")
        self.assertAlmostEqual(sum(row[f"video_{i}"] for i in range(8)), 1., places=5)
        self.assertTrue(all(row[k] is None for k in ACC))
        streams = subprocess.check_output(["ffprobe", "-v", "error", "-show_entries",
                                           "stream=codec_type", "-of", "csv=p=0",
                                           str(self.folder / row["clip"])], text=True)
        self.assertEqual(streams.strip(), "video")

    def test_tracking_anchors_filters_ambiguous_low_conf_and_dedupes(self):
        good_box = dict(t=1.5, box_2d=[100, 200, 800, 600])
        chunks = [
            dict(status="COMPLETED", media_start_secs=10.0, media_end_secs=20.0, target_confidence=0.92,
                 target_cues=json.dumps(dict(ambiguous=False, confidence=0.9, frame_region="center",
                                             station="barbell", boxes=[good_box, good_box, dict(t=12.0, box_2d=[1, 2, 3, 4]),
                                                                       dict(t=2.0, box_2d=[500, 100, 400, 300])]))),
            dict(status="COMPLETED", media_start_secs=20.0, media_end_secs=30.0, target_confidence=0.95,
                 target_cues=dict(ambiguous=False, confidence=0.0, frame_region="left", station="box",
                                  boxes=[dict(t=3.0, box_2d=[10, 20, 500, 600])])),
            dict(status="COMPLETED", media_start_secs=30.0, media_end_secs=40.0, target_confidence=0.95,
                 target_cues=dict(ambiguous=True, confidence=0.95, boxes=[dict(t=1.0, box_2d=[10, 20, 50, 60])])),
            dict(status="COMPLETED", media_start_secs=40.0, media_end_secs=50.0, target_confidence=0.5,
                 target_cues=dict(ambiguous=False, confidence=0.9, boxes=[dict(t=1.0, box_2d=[10, 20, 50, 60])])),
            dict(status="COMPLETED", media_start_secs=None, media_end_secs=None, start_secs=0.0, end_secs=10.0,
                 target_confidence=0.95, target_cues=dict(ambiguous=False, confidence=0.95, boxes=[good_box])),
            dict(status="COMPLETED", media_start_secs=50.0, media_end_secs=60.0, target_confidence=0.0,
                 target_cues=dict(ambiguous=False, confidence=0.0, boxes=[good_box])),
        ]
        anchors = tracking_anchors(chunks)
        self.assertEqual(len(anchors), 2)
        self.assertEqual(anchors[0]["t"], 11.5)
        self.assertEqual(anchors[0]["box_2d"], [100.0, 200.0, 800.0, 600.0])
        self.assertEqual(anchors[0]["station"], "barbell")
        self.assertEqual(anchors[1]["t"], 23.0)
        self.assertEqual(anchors[1]["confidence"], 0.95)

    def test_pause_boundaries_and_padded_bounds(self):
        chunks = [
            dict(start_secs=0.0, end_secs=10.0, media_start_secs=0.0, media_end_secs=10.0),
            dict(start_secs=25.0, end_secs=35.0, media_start_secs=10.0, media_end_secs=20.0),
            dict(start_secs=35.2, end_secs=45.2, media_start_secs=20.0, media_end_secs=30.0),
        ]
        cuts = pause_boundaries(chunks)
        self.assertEqual(cuts, [10.0])
        self.assertEqual(_padded_bounds(10.0, 12.0, 1.5, 30.0, cuts), (10.0, 13.5))
        self.assertEqual(_padded_bounds(8.5, 10.0, 1.5, 30.0, cuts), (7.0, 10.0))
        self.assertEqual(_padded_bounds(0.2, 1.0, 1.5, 30.0, cuts), (0.0, 2.5))
        self.assertEqual(_padded_bounds(29.0, 29.8, 1.5, 30.0, cuts), (27.5, 30.0))

    def test_rest_events_priority_margin_and_unassessed_exclusions(self):
        progress = dict(
            clock="media",
            intervals=[
                dict(start_secs=0.0, end_secs=10.0, activity="exercise"),
                dict(start_secs=10.0, end_secs=20.0, activity="rest"),
                dict(start_secs=20.0, end_secs=25.0, activity="exercise"),
            ],
            unassessed=[
                dict(start_secs=25.0, end_secs=45.0, clock="media", reason="skipped_non_exercise"),
                dict(start_secs=45.0, end_secs=65.0, clock="media", reason="not_analyzed"),
                dict(start_secs=65.0, end_secs=85.0, clock="media", reason="target_not_visible"),
                dict(start_secs=85.0, end_secs=105.0, clock="media", reason="unconfirmed_target_or_activity"),
            ],
        )
        confirmations = [
            dict(id=1, status="confirmed", outcome="rest", start_secs=20.5, end_secs=24.5),
        ]
        spans = rest_events(progress, confirmations=confirmations, reps=[(1.0, 3.0, "Squat")], max_samples=10)
        sources = {src for _, _, _, src in spans}
        self.assertEqual(sources, {"confirmed_rest", "observed_rest", "skipped_non_exercise"})
        # confirmed_rest overrides the AI exercise interval; observed_rest keeps 1.0s margin.
        self.assertIn((20.5, 24.5, "Rest", "confirmed_rest"), spans)
        self.assertIn((11.0, 15.0, "Rest", "observed_rest"), spans)
        # Never sample not_analyzed, target_not_visible, or unconfirmed_target_or_activity.
        for s, e, label, _ in spans:
            self.assertEqual(label, "Rest")
            self.assertLessEqual(e, 45.0)
        # Cap is honored with confirmed_rest prioritized.
        capped = rest_events(progress, confirmations=confirmations, reps=[], max_samples=2)
        self.assertEqual(len(capped), 2)
        self.assertTrue(any(src == "confirmed_rest" for _, _, _, src in capped))

    def test_match_confirmation_outcomes(self):
        reps = [(1.0, 2.0, "Power Clean"), (2.5, 3.5, "Power-Clean"), (10.0, 12.0, "Burpee")]
        exact = [dict(id=1, status="confirmed", outcome="completed", movement="Power Clean",
                      start_secs=0.5, end_secs=4.0, reps=2)]
        self.assertEqual(match_confirmation(1.0, 2.0, "Power Clean", reps, exact), ("confirmed_exact", 1))
        mismatch = [dict(exact[0], reps=3)]
        self.assertEqual(match_confirmation(1.0, 2.0, "Power Clean", reps, mismatch), ("confirmed_count_mismatch", 1))
        rest_ov = [dict(exact[0], outcome="rest", movement="", reps=None)]
        self.assertEqual(match_confirmation(1.0, 2.0, "Power Clean", reps, rest_ov), ("rest_override", 1))
        mov_mm = [dict(exact[0], movement="Deadlift")]
        self.assertEqual(match_confirmation(1.0, 2.0, "Power Clean", reps, mov_mm), ("confirmed_movement_mismatch", 1))
        interval_only = [dict(exact[0], reps=None)]
        self.assertEqual(match_confirmation(1.0, 2.0, "Power Clean", reps, interval_only), ("confirmed_interval", 1))
        self.assertEqual(match_confirmation(10.0, 12.0, "Burpee", reps, exact), ("unconfirmed", None))

    def test_bout_spans_splits_long_and_respects_cuts(self):
        reps = [(1.0, 2.0, "Squat"), (15.0, 16.0, "Squat"), (200.0, 202.0, "Run"), (390.0, 392.0, "Run")]
        progress = dict(clock="media", intervals=[
            dict(start_secs=0.0, end_secs=3.0, activity="exercise"),
            dict(start_secs=3.3, end_secs=17.0, activity="exercise"),
            dict(start_secs=100.0, end_secs=500.0, activity="exercise"),
        ])
        bouts = bout_spans(progress, reps, cuts=[3.1])
        # Cut at 3.1 prevents merging [0,3] and [3.3,17]; 400s bout splits <= 180s with overlap.
        self.assertGreaterEqual(len(bouts), 4)
        for b in bouts:
            self.assertLessEqual(b["end_sec"] - b["start_sec"], 180.0 + 1e-6)
        self.assertEqual(bouts[0]["end_sec"], 3.0)
        self.assertEqual(bouts[1]["start_sec"], 3.3)
        # Fallback when progress is absent groups close reps without crossing cut.
        fallback = bout_spans(None, [(1.0, 2.0, "Squat"), (5.0, 6.0, "Squat"), (8.0, 9.0, "Squat")], cuts=[7.0])
        self.assertEqual(len(fallback), 2)
        self.assertEqual((fallback[0]["start_sec"], fallback[0]["end_sec"]), (1.0, 6.0))
        self.assertEqual((fallback[0]["owner_start_sec"], fallback[0]["owner_end_sec"]), (1.0, 6.0))

        # N02: 200s bout split assigns disjoint owner spans across the 5s overlap.
        split_bouts = bout_spans(
            dict(clock="media", intervals=[dict(start_secs=0.0, end_secs=200.0, activity="exercise")]),
            [(99.0, 100.0, "Squat")],
        )
        self.assertEqual(len(split_bouts), 2)
        self.assertAlmostEqual(split_bouts[0]["owner_end_sec"], split_bouts[1]["owner_start_sec"], places=4)
        self.assertGreater(split_bouts[0]["end_sec"], split_bouts[1]["start_sec"])

    def test_rest_events_subtracts_unassessed_overlap_from_observed_rest(self):
        # R05: target_not_visible overlapping observed_rest must be subtracted.
        progress = dict(
            clock="media",
            intervals=[dict(start_secs=1.0, end_secs=10.0, activity="rest")],
            unassessed=[
                dict(start_secs=1.0, end_secs=5.0, clock="media", reason="target_not_visible"),
                dict(start_secs=7.0, end_secs=9.0, clock="media", reason="not_analyzed"),
            ],
        )
        spans = rest_events(progress, confirmations=[], reps=[], max_samples=10)
        for s, e, _, src in spans:
            self.assertEqual(src, "observed_rest")
            self.assertGreaterEqual(s, 5.0 - 1e-6)
            self.assertLessEqual(e, 7.0 + 1e-6)
        # Full overlap yields zero observed_rest samples.
        full_ov = dict(
            clock="media",
            intervals=[dict(start_secs=1.0, end_secs=5.0, activity="rest")],
            unassessed=[dict(start_secs=1.0, end_secs=5.0, clock="media", reason="target_not_visible")],
        )
        self.assertEqual(rest_events(full_ov, confirmations=[], reps=[], max_samples=10), [])
        # Explicit skipped_non_exercise stays eligible.
        explicit = dict(
            clock="media",
            intervals=[],
            unassessed=[dict(start_secs=10.0, end_secs=14.0, clock="media", reason="skipped_non_exercise")],
        )
        self.assertEqual(
            rest_events(explicit, confirmations=[], reps=[], max_samples=10),
            [(10.0, 14.0, "Rest", "skipped_non_exercise")],
        )

    @unittest.skipUnless(shutil.which("ffprobe") and shutil.which("ffmpeg"), "FFmpeg needed")
    def test_v2_extract_cfr_static_rest_acc_and_bouts(self):
        video = self.folder / "tall.mp4"
        subprocess.run([
            "ffmpeg", "-v", "error", "-nostdin",
            "-f", "lavfi", "-i", "testsrc2=size=1080x1920:rate=24:duration=2",
            "-f", "lavfi", "-i", "color=c=gray:s=1080x1920:r=24:d=3",
            "-filter_complex", "[0:v][1:v]concat=n=2:v=1:a=0[v]",
            "-map", "[v]", "-c:v", "libx264", "-pix_fmt", "yuv420p", str(video),
        ], check=True)
        sensor = self.folder / "full_sensor.ndjson"
        packets = [
            dict(k="meta", clock_source="capture_clock"),
            dict(k="acc", t=0, dt=20, v=[[0.1, 0.2, 0.9]] * 250, stream_id=1),
            dict(k="end", t=5000),
        ]
        sensor.write_text("".join(json.dumps(p) + "\n" for p in packets))
        chunks = [dict(start_secs=0.0, end_secs=5.0, media_start_secs=0.0, media_end_secs=5.0)]
        anchors = [dict(t=1.0, box_2d=[100, 100, 900, 900], confidence=0.95,
                        frame_region="center", station="barbell", chunk_start=0.0, chunk_end=5.0)]
        reps = [(0.5, 1.5, "Squat")]
        rest = [(2.1, 4.8, "Rest", "observed_rest")]
        confs = [dict(id=7, status="confirmed", outcome="completed", movement="Squat",
                      start_secs=0.0, end_secs=2.0, reps=1)]
        out = self.folder / "out"
        out.mkdir()
        bouts = [dict(start_sec=0.5, end_sec=1.5, movements=["Squat"], reps=reps, confirmations=confs)]
        bout_rows, bw = extract_bouts(video, sensor, chunks, bouts, anchors, out)
        self.assertEqual(bw, [])
        self.assertEqual(len(bout_rows), 1)
        self.assertEqual(bout_rows[0]["clip_fps"], 30)
        self.assertTrue((out / bout_rows[0]["acc_file"]).is_file())

        rows, rw = extract(
            video, sensor, chunks, reps, out,
            rest_spans=rest, confirmations=confs, anchors=anchors,
            bout_lookup=lambda s, e: bout_rows[0]["id"],
        )
        self.assertEqual(rw, [])
        self.assertEqual(len(rows), 2)
        rep_row, rest_row = rows
        self.assertEqual(rep_row["sample_kind"], "rep")
        self.assertEqual(rep_row["confirmation_status"], "confirmed_exact")
        self.assertEqual(rep_row["bout_id"], "b00001")
        self.assertEqual(rep_row["tracking_boxes"], 1)
        self.assertEqual(rep_row["clip_start_sec"], 0.0)
        self.assertEqual(rep_row["clip_end_sec"], 3.0)
        self.assertEqual(rep_row["core_offset_start"], 0.5)
        self.assertEqual(rep_row["core_offset_end"], 1.5)
        self.assertAlmostEqual(sum(rep_row[f"video_{i}"] for i in range(8)), 1., places=5)
        acc_doc = json.loads((out / rep_row["acc_file"]).read_text())
        self.assertTrue(acc_doc["continuous_core"])
        self.assertGreater(len(acc_doc["samples"]), 100)

        # Static gray Rest clip is retained with zero motion rather than dropped.
        self.assertEqual(rest_row["sample_kind"], "rest")
        self.assertEqual(rest_row["movement"], "Rest")
        self.assertEqual(rest_row["rest_source"], "observed_rest")
        self.assertEqual(sum(rest_row[f"video_{i}"] for i in range(8)), 0.0)
        self.assertTrue((out / rest_row["acc_file"]).is_file())

        probe = subprocess.check_output([
            "ffprobe", "-v", "error", "-select_streams", "v:0",
            "-show_entries", "stream=width,height,r_frame_rate",
            "-of", "csv=p=0", str(out / rep_row["clip"]),
        ], text=True).strip()
        self.assertEqual(probe, "720,1280,30/1")
