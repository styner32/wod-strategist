import argparse
import contextlib
import fcntl
import hashlib
import io
import json
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest.mock import Mock, patch

import features
import learn
import run
import sources


class LocalQueue(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.data = Path(tmp.name)
        (self.data / "sessions").mkdir()
        self.args = argparse.Namespace(offline=False, limit=None, retry=False, profile=1)
        self.api = object.__new__(sources.API)
        self.api.profile = 1
        self.catalog = {}
        self.active = "WOD-20261216-01M9RRNWK80033ZG48X68P3QAX"
        self.old = "P1-WOD-2026-10-29-08-20"
        self.rep = dict(start_secs=.1, end_secs=.8, complete=True, unit="reps", movement="Deadlift")
        self.progress = dict(clock="media", intervals=[dict(rep_events=[self.rep])])
        for ctx in (contextlib.redirect_stdout(io.StringIO()), patch.object(sources, "replays", return_value={}),
                    patch.object(sources, "API", return_value=self.api)):
            ctx.__enter__()
            self.addCleanup(ctx.__exit__, None, None, None)

    def record(self, sid, i, day=16):
        return dict(session_id=sid, id=i, profile_id=1, created_at=f"2026-12-{day:02d}T18:30:00Z",
                    workout_at="2026-12-15T16:10:00Z", wod_description="</script>")

    def test_history_cursor_and_archive_ownership(self):
        page = [self.record("session-"+str(i), i) for i in range(101, 1, -1)]
        self.api.request = Mock(side_effect=[page, [self.record(self.old, 1, 12)],
                                             [self.record(self.active, 102, 17)]])
        catalog = self.api.history()
        self.assertEqual(len(catalog), 102)
        self.assertEqual(self.api.request.call_args_list[1].kwargs["before_id"], 2)
        self.assertTrue(catalog[self.active]["archived"])
        self.assertEqual(run.ordered(catalog)[0]["session_id"], self.active)
        self.assertEqual(catalog[self.active]["day"], "2026-12-16")
        for bad in (dict(self.record(self.old, 1), profile_id=10), self.record("P2-WOD-2026-10-29-08-20", 1),
                    self.record("../other", 1)):
            self.api.request = Mock(return_value=[bad])
            with self.assertRaises(sources.SourceError):
                self.api.history()

    def test_history_skips_owned_legacy_colon_session_ids_but_rejects_foreign_ones(self):
        self.api.request = Mock(side_effect=[
            [
                self.record("WOD-2026-02-03-19:30", 3),
                self.record("P1-WOD-2026-02-03-19:30", 2),
                self.record(self.active, 1),
            ],
            [],
        ])
        catalog = self.api.history()
        self.assertEqual(list(catalog), [self.active])
        for bad in (
            self.record("P2-WOD-2026-02-03-19:30", 4),
            dict(self.record("WOD-2026-02-03-19:30", 5), profile_id=10),
            self.record("../other", 6),
        ):
            self.api.request = Mock(return_value=[bad])
            with self.assertRaises(sources.SourceError):
                self.api.history()

    def test_go_fractional_timestamp_is_portable(self):
        for digits in ("1", "12", "1234", "12345", "123456789"):
            time = sources.timestamp(f"2026-12-17T21:00:00.{digits}Z")
            self.assertEqual(time.microsecond, int(digits[:6].ljust(6, "0")))
            self.assertEqual(time.day, 18)

    def test_check_reads_only_first_video_byte_and_pinned_sensor_metadata(self):
        self.api.bucket = "test-bucket"
        uid = "bbccddaa-1234-4def-8cde-123456789012"
        sensor = dict(version=2, request_id=uid, source_generation="987654321")
        analysis = dict(self.record(self.active, 1), sensor_version="2", sensor_state="COMPLETED",
                        sensor_summary=sensor, workout_progress=self.progress)
        self.api.request = Mock(side_effect=[[analysis], [],
            dict(session_id=self.active, analysis=analysis, chunks=[dict(
                start_secs=0, end_secs=3, media_start_secs=0, media_end_secs=3)]),
            dict(kind="merged", session_id=self.active, download_url="https://storage.googleapis.com/x?test"),
            dict(state="COMPLETED", request_id=uid, version="2")])
        self.api.opener = Mock()
        response = Mock()
        self.api.opener.open.return_value = contextlib.nullcontext(response)
        response.read.return_value = b"x"
        with patch("sources.shutil.which", return_value="gsutil"), patch("sources.subprocess.run") as call:
            self.assertEqual(run.check(1, 1), 0)
            self.assertEqual(call.call_args.args[0], [
                "gsutil", "-q", "stat", f"gs://test-bucket/videos/1/{self.active}/sensor_telemetry_v2_{uid}.ndjson#987654321"])
        req = self.api.opener.open.call_args.args[0]
        self.assertEqual(req.get_header("Range"), "bytes=0-0")
        self.assertFalse(req.has_header("Authorization"))
        response.read.assert_called_once_with(1)

    def test_sensor_metadata_mismatch_skips_storage_read(self):
        self.api.bucket = "test-bucket"
        uid = "bbccddaa-1234-4def-8cde-123456789012"
        self.api.request = Mock(return_value=dict(state="COMPLETED", request_id=uid, version="2"))
        ref = dict(state="COMPLETED", version="2", summary_version=2, request_id=uid, generation="88")
        with patch("sources.shutil.which", return_value="gsutil"), patch("sources.subprocess.run") as call:
            for bad in (dict(ref, summary_version=3), dict(ref, request_id="other"), dict(ref, generation="*")):
                with self.assertRaises(sources.SourceError):
                    self.api.sensor(self.active, bad, self.data / "sensor.ndjson")
            call.assert_not_called()

    def test_one_at_a_time_recover_after_error_skip_completed_and_retry(self):
        self.api.request = Mock(side_effect=[[self.record(self.old, 2, 12), self.record(self.active, 1)], []])
        self.api.history = Mock(return_value=self.api.history())
        self.api.analysis = Mock(side_effect=[sources.SourceError("busy"), (None, [], None), (None, [], None)])
        self.args.limit = 1
        self.assertTrue(run.sync(self.data, self.catalog, self.args))
        self.assertEqual(self.catalog[self.active]["status"], "failed")
        self.assertTrue(run.sync(self.data, self.catalog, self.args))
        self.assertEqual(self.catalog[self.old]["status"], "skipped")
        self.assertFalse(run.sync(self.data, self.catalog, self.args))
        self.assertFalse(run.sync(self.data, self.catalog, self.args))
        self.assertEqual([call.args[0] for call in self.api.analysis.call_args_list],
                         [self.active, self.old, self.active])

    def test_replay_deduplication_uses_original_day(self):
        runs = self.data / "runs"
        for n, sid in enumerate([self.active, self.active, self.old], 1):
            folder = runs / f"session-{n}"
            folder.mkdir(parents=True)
            (folder / "merged.mp4").touch()
            run.write(folder / "report.json", dict(status="passed", session_id=folder.name, profile_id=10,
                      started_at=f"2026-12-1{n}T00:00:00Z", fixture=dict(source_profile_id=1, source_session_id=sid)))
        with patch.object(sources, "replays", ORIGINAL_REPLAYS):
            records = run.ordered(sources.replays(1, runs))
            self.assertEqual([row["run"] for row in records], ["session-2", "session-3"])
            self.assertEqual(records[1]["day"], "2026-10-29")
            self.assertFalse(sources.replays(2, runs))

    def test_chunk_fallback_absolute_media_and_not_capture(self):
        obs = dict(target_state="identified", activity_state="exercise", duration_secs=1, events=[self.rep])
        chunk = dict(status="COMPLETED", start_secs=32, end_secs=33, media_start_secs=10, media_end_secs=10.5,
                     movement_observations=obs)
        self.assertEqual(features.chunk_events([chunk]), [(10.05, 10.4, "Deadlift")])
        for bad in (dict(chunk, media_start_secs=None), dict(chunk, movement_observations=dict(obs,target_state="unknown"))):
            self.assertEqual(features.chunk_events([bad]), [])

    def test_api_signed_url_does_not_receive_app_credentials(self):
        self.api.request = Mock(side_effect=[None, dict(kind="encoded", session_id=self.old,
                                 download_url="https://storage.googleapis.com/example/video?test")])
        self.api.opener = Mock()
        body = io.BytesIO(b"data")
        body.headers = {"Content-Length": "4"}
        self.api.opener.open.return_value = body
        self.assertEqual(self.api.video(self.old, self.data / "copy.mp4"), "encoded")
        self.assertEqual(self.api.request.call_args_list[0].kwargs["profile_id"], 1)
        self.api.opener.open.assert_called_once_with("https://storage.googleapis.com/example/video?test", timeout=90)

    def test_sensor_identity_and_hash(self):
        src = self.data / "test.ndjson"
        run.write(src, json.dumps(dict(k="meta", workout_session_id=self.active, profile_id=1, base_epoch_ms=123)))
        self.assertEqual(sources.validate_sensor(src, self.active, 1), src)
        self.assertIsNone(sources.validate_sensor(src, self.active, 1, "wrong"))
        self.assertIsNone(sources.validate_sensor(src, self.old, 1))

    @unittest.skipUnless(shutil.which("ffmpeg") and shutil.which("ffprobe"), "requires FFmpeg")
    def test_download_to_csv_review_import_idempotency_no_sensor(self):
        movie = self.data / "video.mp4"
        subprocess.run(["ffmpeg", "-v", "error", "-nostdin", "-f", "lavfi", "-i",
                        "testsrc2=size=80x100:rate=30:duration=1", "-c:v", "libx264", str(movie)], check=True)
        self.progress["media_source_id"] = "media-sha256:" + hashlib.sha256(movie.read_bytes()).hexdigest()
        segment = dict(start_secs=0, end_secs=1, media_start_secs=0, media_end_secs=1)
        analysis = {"session_id": self.active, "analysis": dict(self.record(self.active, 1),
                    sensor_state="COMPLETED", workout_progress=self.progress), "chunks": [segment]}
        self.api.request = Mock(side_effect=[[self.record(self.active, 1)], [], analysis, {"records": []}, analysis])
        self.api.sensor = Mock(return_value=None)
        self.api.history = Mock(return_value=self.api.history())
        self.api.video = Mock(side_effect=lambda sid, p: shutil.copyfile(movie, p) and "merged")
        self.assertFalse(run.sync(self.data, self.catalog, self.args))
        row, = run.render(self.data, self.catalog)
        self.assertIsNone(row["acc_x"])
        self.assertTrue((self.data / row["clip"]).exists())
        self.assertIn(r"\u003c/script>", (self.data / "review.html").read_text())
        path = self.data / "motion-decisions.json"
        run.write(path, {"version": 2, "decisions": {row["id"]: "accept"}})
        run.commit_decisions(self.data, self.catalog, path, False)
        self.assertFalse(run.sync(self.data, self.catalog, self.args))
        self.assertEqual(self.api.video.call_count, 1)
        self.assertEqual(run.render(self.data, self.catalog)[0]["decision"], "accept")
        self.assertTrue(self.catalog[self.active]["needs_sensor"])
        sensor = self.data / "sensor.ndjson"
        packets = [dict(k="meta", clock_source="capture_clock"),
                   dict(k="acc", t=0, dt=20, v=[[1, 2, 3]] * 50), dict(k="end", t=1000)]
        sensor.write_text("".join(json.dumps(p) + "\n" for p in packets))
        self.api.sensor.return_value = sensor
        self.args.retry = True
        self.assertFalse(run.sync(self.data, self.catalog, self.args))
        self.assertEqual(self.api.video.call_count, 1)
        enriched, = run.render(self.data, self.catalog)
        self.assertEqual((enriched["id"], enriched["decision"], enriched["acc_x"]), (row["id"], "accept", 1))
        self.assertTrue(enriched["acc_file"])
        self.assertTrue((self.data / enriched["acc_file"]).is_file())
        self.assertTrue((self.data / "sessions" / self.active / "tracking.json").is_file())
        self.assertTrue((self.data / "sessions" / self.active / "bouts.json").is_file())
        manifest = [json.loads(line) for line in (self.data / "manifest.jsonl").read_text().splitlines()]
        self.assertEqual(len(manifest), 1)
        self.assertEqual(manifest[0]["split"], "train")
        self.assertEqual(manifest[0]["tracking_file"], f"sessions/{self.active}/tracking.json")
        run.write(path, {"version": 2, "decisions": {row["id"]: "pending"}})
        with self.assertRaises(sources.SourceError):
            run.commit_decisions(self.data, self.catalog, path, False)
        self.assertEqual(run.read(self.data / "decisions.json")[row["id"]], "accept")
        run.commit_decisions(self.data, self.catalog, path, True)
        self.assertEqual(run.read(self.data / "decisions.json")[row["id"]], "pending")
        self.assertFalse(list(self.data.glob(".extract-*")))

    @unittest.skipUnless(shutil.which("ffmpeg") and shutil.which("ffprobe"), "requires FFmpeg")
    def test_upgrade_v2_preserves_reviewed_ids_and_rejects_hash_mismatch(self):
        movie = self.data / "video.mp4"
        subprocess.run(["ffmpeg", "-v", "error", "-nostdin", "-f", "lavfi", "-i",
                        "testsrc2=size=80x100:rate=30:duration=2", "-c:v", "libx264", str(movie)], check=True)
        vid_hash = hashlib.sha256(movie.read_bytes()).hexdigest()
        rep = dict(start_secs=0.2, end_secs=1.0, complete=True, unit="reps", movement="Deadlift")
        progress = dict(clock="media", source_version="v1",
                        media_source_id="media-sha256:" + vid_hash,
                        intervals=[dict(start_secs=0.0, end_secs=2.0, activity="exercise", rep_events=[rep])])
        chunks = [dict(status="COMPLETED", start_secs=0, end_secs=2, media_start_secs=0, media_end_secs=2,
                       target_confidence=0.95,
                       target_cues=dict(ambiguous=False, confidence=0.95, boxes=[dict(t=0.5, box_2d=[10, 20, 800, 700])]))]
        rep_id = hashlib.sha256(json.dumps([self.active, vid_hash, "Deadlift", 0.2, 1.0]).encode()).hexdigest()[:24]
        sess_dir = self.data / "sessions" / self.active
        (sess_dir / "clips").mkdir(parents=True)
        (sess_dir / "clips/r00001.mp4").touch()
        run.write(sess_dir / "rows.json", [dict(
            id=rep_id, session_id=self.active, day="2026-12-16", movement="Deadlift",
            start_sec=0.2, end_sec=1.0, seconds=0.8, clip=f"sessions/{self.active}/clips/r00001.mp4",
            black_frames_10fps=0, **{f"video_{i}": 0.125 for i in range(8)}, **dict.fromkeys(features.ACC),
        )])
        run.write(sess_dir / "source.json", dict(session_id=self.active, source="history", video_sha256=vid_hash))
        run.write(self.data / "decisions.json", {rep_id: "accept"})
        self.catalog[self.active] = dict(
            session_id=self.active, day="2026-12-16", title="Test", sort=1, source="history", status="ready", note="v1",
        )
        # Legacy v1 session renders cleanly with default v2 fields.
        legacy_rows = run.render(self.data, self.catalog)
        self.assertEqual(legacy_rows[0]["sample_kind"], "rep")
        self.assertEqual(legacy_rows[0]["confirmation_status"], "unconfirmed")

        analysis = {"session_id": self.active, "analysis": dict(self.record(self.active, 1),
                    sensor_state="NONE", workout_progress=progress), "chunks": chunks}
        self.api.history = Mock(return_value={self.active: dict(
            session_id=self.active, day="2026-12-16", title="Test", sort=1, source="history", archived=False, record_id=1,
        )})
        self.api.request = Mock(side_effect=[analysis, {"records": []}])
        self.api.video = Mock(side_effect=lambda sid, p: shutil.copyfile(movie, p) and "merged")
        self.args.upgrade_v2 = True
        self.args.no_bouts = False
        self.assertFalse(run.sync(self.data, self.catalog, self.args))
        self.assertEqual(run.read(sess_dir / "source.json")["schema_version"], 2)
        self.assertEqual(run.read(self.data / "decisions.json")[rep_id], "accept")
        upgraded = run.render(self.data, self.catalog)
        self.assertEqual(upgraded[0]["id"], rep_id)
        self.assertEqual(upgraded[0]["tracking_boxes"], 1)
        self.assertEqual(upgraded[0]["bout_id"], "b00001")
        self.assertEqual(upgraded[0]["clip_start_sec"], 0.0)
        self.assertEqual(upgraded[0]["clip_end_sec"], 2.0)

        # Refuse upgrade if video_sha256 mismatches existing reviewed session.
        run.write(sess_dir / "source.json", dict(session_id=self.active, source="history", video_sha256="other"))
        self.api.request = Mock(side_effect=[analysis, {"records": []}])
        self.assertTrue(run.sync(self.data, self.catalog, self.args))
        self.assertEqual(self.catalog[self.active]["status"], "ready")
        self.assertIn("해시 불일치", self.catalog[self.active]["note"])

    def test_status_and_predict_report_training_provenance(self):
        root = self.data / "data_root"
        prof = root / "1"
        (prof / "sessions" / self.old).mkdir(parents=True)
        (prof / "sessions" / self.active).mkdir(parents=True)

        def make_row(sid, day, rid, movement, idx):
            return dict(
                id=rid, session_id=sid, day=day, movement=movement,
                start_sec=0.0, end_sec=1.0, seconds=1.0, clip=f"sessions/{sid}/clips/{rid}.mp4",
                black_frames_10fps=0,
                **{f"video_{i}": float(i == idx) for i in range(8)},
                **dict.fromkeys(features.ACC),
            )

        old_rows = [
            make_row(self.old, "2026-10-29", "old1", "Squat", 0),
            make_row(self.old, "2026-10-29", "old2", "Deadlift", 1),
        ]
        new_rows = [make_row(self.active, "2026-12-16", "new1", "Squat", 0)]
        run.write(prof / "sessions" / self.old / "rows.json", old_rows)
        run.write(prof / "sessions" / self.active / "rows.json", new_rows)
        run.write(prof / "catalog.json", {
            self.old: dict(session_id=self.old, day="2026-10-29", title="Old", sort=1, source="history", status="ready", count=2, note="ok"),
            self.active: dict(session_id=self.active, day="2026-12-16", title="New", sort=2, source="history", status="ready", count=1, note="ok"),
        })
        run.write(prof / "decisions.json", {"old1": "accept", "old2": "accept", "new1": "accept"})
        learn.train([dict(r, decision="accept") for r in old_rows], prof / "models")

        with patch.object(run, "DATA", root):
            buf = io.StringIO()
            with patch("sys.argv", ["run.py", "status"]), contextlib.redirect_stdout(buf):
                self.assertEqual(run.main(), 0)
            status_out = buf.getvalue()
            self.assertIn("모델 상태: 재학습필요 (미반영 채택 +1 / 제외 -0", status_out)
            self.assertIn(f"학습완료 2 Old", status_out)
            self.assertIn(f"미학습(재학습필요) 1 New", status_out)

            # Default predict prefers untrained accepted sample when no pending sample exists.
            buf = io.StringIO()
            with patch("sys.argv", ["run.py", "predict"]), contextlib.redirect_stdout(buf):
                self.assertEqual(run.main(), 0)
            pred_new = buf.getvalue()
            self.assertIn("new1", pred_new)
            self.assertIn("[미학습 샘플]", pred_new)

            buf = io.StringIO()
            with patch("sys.argv", ["run.py", "predict", "old1"]), contextlib.redirect_stdout(buf):
                self.assertEqual(run.main(), 0)
            pred_old = buf.getvalue()
            self.assertIn("[이미 학습에 사용됨 (평가 근거 아님)]", pred_old)

    def test_relabels_roundtrip_conflict_and_manifest_pose_metadata(self):
        sess_dir = self.data / "sessions" / self.active
        sess_dir.mkdir(parents=True)
        row = dict(
            id="r1", session_id=self.active, day="2026-12-16", movement="Deadlift",
            start_sec=1.0, end_sec=2.0, seconds=1.0, clip=f"sessions/{self.active}/clips/r00001.mp4",
            clip_start_sec=0.0, clip_end_sec=3.0, core_offset_start=1.0, core_offset_end=2.0,
            black_frames_10fps=0, tracking_boxes=1,
            **{f"video_{i}": 0.125 for i in range(8)},
            **dict.fromkeys(features.ACC),
        )
        row2 = dict(row, id="r2", movement="Squat", start_sec=3.0, end_sec=4.0)
        run.write(sess_dir / "rows.json", [row, row2])
        run.write(sess_dir / "tracking.json", {
            "version": 1,
            "anchors": [dict(t=1.5, box_2d=[100, 200, 800, 600], confidence=0.95)],
        })
        run.write(sess_dir / "pose_index.json", {
            "version": 1,
            "clips": {
                "r1": dict(
                    pose_file=f"sessions/{self.active}/poses/r00001.npz",
                    target_coverage=0.96, mean_kpt_score=0.88,
                    qa_preview=f"qa_previews/{self.active}_r00001.mp4",
                )
            },
            "bouts": {},
        })
        self.catalog[self.active] = dict(
            session_id=self.active, day="2026-12-16", title="Relabel", sort=1,
            source="history", status="ready", count=2, note="ok",
        )

        # Backward-compat import without relabels key.
        dec_path = self.data / "motion-decisions.json"
        run.write(dec_path, {"version": 2, "decisions": {"r1": "accept", "r2": "accept"}})
        run.commit_decisions(self.data, self.catalog, dec_path, False)

        # Relabel r1 Deadlift -> Power Clean.
        run.write(dec_path, {"version": 2, "decisions": {"r1": "accept"}, "relabels": {"r1": "Power Clean"}})
        run.commit_decisions(self.data, self.catalog, dec_path, False)

        # Conflict rejected without --replace; allowed with --replace.
        run.write(dec_path, {"version": 2, "decisions": {"r1": "accept"}, "relabels": {"r1": "Clean"}})
        with self.assertRaises(sources.SourceError):
            run.commit_decisions(self.data, self.catalog, dec_path, False)
        run.commit_decisions(self.data, self.catalog, dec_path, True)

        rows = run.render(self.data, self.catalog)
        r1 = next(r for r in rows if r["id"] == "r1")
        self.assertEqual((r1["original_movement"], r1["movement"], r1["relabeled"]), ("Deadlift", "Clean", True))

        html = (self.data / "review.html").read_text()
        self.assertNotIn("__MOVEMENTS__", html)
        self.assertIn("Clean", html)
        self.assertIn('"train_status_code"', html)
        self.assertIn('"box_2d": [100, 200, 800, 600]', html)

        manifest = [json.loads(line) for line in (self.data / "manifest.jsonl").read_text().splitlines()]
        m1 = next(m for m in manifest if m["id"] == "r1")
        self.assertEqual(m1["original_movement"], "Deadlift")
        self.assertEqual(m1["movement"], "Clean")
        self.assertTrue(m1["relabeled"])
        self.assertEqual(m1["pose_coverage"], 0.96)
        self.assertEqual(m1["pose_file"], f"sessions/{self.active}/poses/r00001.npz")
        self.assertEqual(m1["qa_preview"], f"qa_previews/{self.active}_r00001.mp4")

        result = learn.train(rows, self.data / "models")
        artifact = json.loads(Path(result["path"]).read_text())
        self.assertIn("Clean", artifact["models"]["video"]["classifiers"])
        self.assertNotIn("Deadlift", artifact["models"]["video"]["classifiers"])

    def test_next_steps_guidance_across_stages(self):
        sess_dir = self.data / "sessions" / self.active
        sess_dir.mkdir(parents=True)
        run.write(sess_dir / "source.json", {"schema_version": 2})
        cat = {
            self.active: dict(session_id=self.active, day="2026-12-16", title="A", sort=2, status="ready"),
            self.old: dict(session_id=self.old, day="2026-10-29", title="B", sort=1, status="queued"),
        }
        rows_pending = [
            dict(id="a1", session_id=self.active, day="2026-12-16", movement="Squat", decision="pending"),
            dict(id="a2", session_id=self.active, day="2026-12-16", movement="Deadlift", decision="accept"),
        ]
        # check always points to sync --limit 1 and honors --profile.
        check_cmds = [c for _, c in run.next_steps("check", 2, self.data, {}, [], {})]
        self.assertEqual(len(check_cmds), 1)
        self.assertIn("--profile 2 sync --limit 1", check_cmds[0])

        # sync with unposed + pending suggests pose, open review.html, and import.
        sync_steps = run.next_steps("sync", 1, self.data, cat, rows_pending, {}, pose_by_id={})
        self.assertTrue(any("pose --mask-bystanders" in c for _, c in sync_steps))
        self.assertTrue(any("review.html" in c for _, c in sync_steps))
        self.assertTrue(any("import " in c for _, c in sync_steps))

        # pose with QA + pending points to review.html and import.
        poses_done = {
            "a1": {"pose_file": "sessions/x/poses/a1.npz", "qa_preview": "qa_previews/a1.mp4"},
            "a2": {"pose_file": "sessions/x/poses/a2.npz", "qa_preview": ""},
        }
        pose_steps = run.next_steps("pose", 1, self.data, cat, rows_pending, {}, pose_by_id=poses_done)
        self.assertTrue(any("review.html" in c for _, c in pose_steps))
        self.assertTrue(any("import " in c for _, c in pose_steps))

        # After accept + train + temporal train + all poses complete, status/import/train point to next queued session.
        rows_done = [dict(r, decision="accept") for r in rows_pending]
        model = {
            "feature_version": learn.FEATURE_VERSION,
            "label_fingerprint": learn.label_fingerprint(((r["id"], r["movement"]) for r in rows_done)),
            "model_sample_ids": {},
            "trained_sample_ids": ["a1", "a2"],
            "trained_sessions": {},
        }
        (self.data / "models").mkdir(exist_ok=True)
        run.write(self.data / "models/temporal_reviewed.json", {
            "feature_version": 2,
            "trained_sample_ids": ["a1", "a2"],
            "config": {"preprocess_version": 2, "pose_channels": 87, "acc_channels": 5},
        })
        for action in ("status", "import", "train", "predict"):
            cmds = [c for _, c in run.next_steps(action, 1, self.data, cat, rows_done, model, pose_by_id=poses_done)]
            self.assertTrue(any("sync --limit 1" in c for c in cmds), f"action={action} cmds={cmds}")
        # train also suggests predict when model exists; import suggests status.
        self.assertTrue(any("predict" in c for _, c in run.next_steps("train", 1, self.data, cat, rows_done, model, pose_by_id=poses_done)))
        self.assertTrue(any("status" in c for _, c in run.next_steps("import", 1, self.data, cat, rows_done, model, pose_by_id=poses_done)))

        # status detects v1 ready session and suggests --upgrade-v2.
        run.write(sess_dir / "source.json", {"schema_version": 1})
        st_v1 = run.next_steps("status", 1, self.data, cat, rows_done, model, pose_by_id=poses_done)
        self.assertTrue(any("sync --upgrade-v2" in c for _, c in st_v1))

        # render() replaces __CMD_PREFIX__ cleanly in review.html.
        run.write(sess_dir / "rows.json", [dict(
            id="a1", session_id=self.active, day="2026-12-16", movement="Squat",
            start_sec=0.0, end_sec=1.0, seconds=1.0, clip="sessions/x/clips/a1.mp4",
            black_frames_10fps=0, **{f"video_{i}": 0.125 for i in range(8)}, **dict.fromkeys(features.ACC),
        )])
        run.render(self.data, {self.active: cat[self.active]})
        self.assertNotIn("__CMD_PREFIX__", (self.data / "review.html").read_text())

        # status suggests train-temporal when posed accepted samples span >= 2 classes and temporal model is missing.
        (self.data / "models/temporal_reviewed.json").unlink()
        st_temp = run.next_steps("status", 1, self.data, cat, rows_done, model, pose_by_id=poses_done)
        self.assertTrue(any("train-temporal" in c for _, c in st_temp))

        # train-temporal CLI delegates cleanly via lazy import and rejects missing deps safely.
        root = self.data / "cli_root"
        prof = root / "1"
        (prof / "sessions" / self.active).mkdir(parents=True)
        run.write(prof / "sessions" / self.active / "rows.json", [dict(
            id="a1", session_id=self.active, day="2026-12-16", movement="Squat",
            start_sec=0.0, end_sec=1.0, seconds=1.0, clip="sessions/x/clips/a1.mp4",
            black_frames_10fps=0, **{f"video_{i}": 0.125 for i in range(8)}, **dict.fromkeys(features.ACC),
        )])
        run.write(prof / "catalog.json", {self.active: cat[self.active]})
        fake_temporal = Mock()
        fake_temporal.train_temporal.return_value = {"path": None}
        with patch.object(run, "DATA", root), patch.dict("sys.modules", {"temporal": fake_temporal}):
            buf = io.StringIO()
            with patch("sys.argv", ["run.py", "train-temporal", "--epochs", "5", "--no-onnx"]), contextlib.redirect_stdout(buf):
                self.assertEqual(run.main(), 0)
        fake_temporal.train_temporal.assert_called_once()
        self.assertEqual(fake_temporal.train_temporal.call_args.kwargs["epochs"], 5)
        self.assertFalse(fake_temporal.train_temporal.call_args.kwargs["export_onnx"])

    def test_status_compacts_queued_and_all_shows_every_item(self):
        root = self.data / "status_root"
        prof = root / "1"
        (prof / "sessions" / self.active).mkdir(parents=True)
        run.write(prof / "sessions" / self.active / "rows.json", [dict(
            id="s1", session_id=self.active, day="2026-12-16", movement="Squat",
            start_sec=0.0, end_sec=1.0, seconds=1.0, clip=f"sessions/{self.active}/clips/s1.mp4",
            black_frames_10fps=0, **{f"video_{i}": 0.125 for i in range(8)}, **dict.fromkeys(features.ACC),
        )])
        catalog = {
            self.active: dict(session_id=self.active, day="2026-12-16", title="ReadyOne", sort=20, source="history", status="ready", count=1, note="ok"),
            self.old: dict(session_id=self.old, day="2026-12-15", title="SkippedOne", sort=19, source="history", status="skipped", count=0, note="none"),
        }
        for i in range(8):
            sid = f"WOD-2026110{i}-01M9RRNWK80033ZG48X68P3QAX"
            catalog[sid] = dict(session_id=sid, day=f"2026-11-0{i}", title=f"Queued{i}", sort=10 + i, source="history", status="queued", count=0, note="대기")
        run.write(prof / "catalog.json", catalog)

        with patch.object(run, "DATA", root):
            buf = io.StringIO()
            with patch("sys.argv", ["run.py", "status"]), contextlib.redirect_stdout(buf):
                self.assertEqual(run.main(), 0)
            out = buf.getvalue()
            self.assertIn("ReadyOne", out)
            self.assertIn("SkippedOne", out)
            self.assertEqual(sum(1 for i in range(8) if f"Queued{i}" in out), run.STATUS_QUEUED_PREVIEW)
            self.assertIn("... 외 미수집 3건 대기", out)
            self.assertIn("status --all", out)

            buf_all = io.StringIO()
            with patch("sys.argv", ["run.py", "status", "--all"]), contextlib.redirect_stdout(buf_all):
                self.assertEqual(run.main(), 0)
            out_all = buf_all.getvalue()
            self.assertEqual(sum(1 for i in range(8) if f"Queued{i}" in out_all), 8)
            self.assertNotIn("... 외 미수집", out_all)

    def test_next_steps_filters_low_coverage_and_rare_class_and_preview_predict(self):
        sess_dir = self.data / "sessions" / self.active
        sess_dir.mkdir(parents=True)
        run.write(sess_dir / "source.json", {"schema_version": 2})
        cat = {self.active: dict(session_id=self.active, day="2026-12-16", title="A", sort=2, status="ready")}
        rows = [
            dict(id="a1", session_id=self.active, day="2026-12-16", movement="Squat", decision="accept"),
            dict(id="a2", session_id=self.active, day="2026-12-16", movement="Squat", decision="accept"),
            dict(id="a3", session_id=self.active, day="2026-12-16", movement="Squat", decision="accept"),
            dict(id="b1", session_id=self.active, day="2026-12-16", movement="Deadlift", decision="accept"),
            dict(id="b2", session_id=self.active, day="2026-12-16", movement="Deadlift", decision="accept"),
            dict(id="b3", session_id=self.active, day="2026-12-16", movement="Deadlift", decision="accept"),
            dict(id="low1", session_id=self.active, day="2026-12-16", movement="Squat", decision="accept"),
            dict(id="short1", session_id=self.active, day="2026-12-16", movement="Deadlift", decision="accept"),
            dict(id="rare1", session_id=self.active, day="2026-12-16", movement="Lunge", decision="accept"),
        ]
        poses = {
            r["id"]: {"pose_file": f"sessions/x/poses/{r['id']}.npz", "target_coverage": 0.9, "frames": 30}
            for r in rows
        }
        poses["low1"]["target_coverage"] = 0.1
        poses["short1"]["frames"] = 1
        (self.data / "models").mkdir(exist_ok=True)
        run.write(self.data / "models/temporal_reviewed.json", {
            "feature_version": 2,
            "trained_sample_ids": ["a1", "a2", "a3", "b1", "b2", "b3"],
            "config": {"preprocess_version": 2, "pose_channels": 87, "acc_channels": 5, "min_coverage": 0.2, "min_class_samples": 3},
        })
        st_steps = run.next_steps("status", 1, self.data, cat, rows, {}, pose_by_id=poses)
        self.assertFalse(any("train-temporal" in c for _, c in st_steps), f"unexpected stale: {st_steps}")

        run.write(self.data / "models/temporal_preview.json", {
            "feature_version": 2,
            "trained_sample_ids": ["a1", "a2", "a3", "b1", "b2", "b3"],
            "artifacts": {"pt": "temporal_preview.pt", "onnx": "temporal_preview.onnx"},
            "config": {"preprocess_version": 2, "pose_channels": 87, "acc_channels": 5, "min_coverage": 0.2, "min_class_samples": 3},
        })
        (self.data / "models/temporal_preview.onnx").write_bytes(b"ox")
        tt_prev = run.next_steps("train-temporal", 1, self.data, cat, rows, {}, pose_by_id=poses, preview=True)
        self.assertTrue(any("predict-temporal --preview --use-onnx" in c for _, c in tt_prev), tt_prev)
        # C04: when artifacts.onnx is empty (--no-onnx), omit --use-onnx from guidance.
        run.write(self.data / "models/temporal_preview.json", {
            "feature_version": 2,
            "trained_sample_ids": ["a1", "a2", "a3", "b1", "b2", "b3"],
            "artifacts": {"pt": "temporal_preview.pt", "onnx": ""},
            "config": {"preprocess_version": 2, "pose_channels": 87, "acc_channels": 5, "min_coverage": 0.2, "min_class_samples": 3},
        })
        tt_no_ox = run.next_steps("train-temporal", 1, self.data, cat, rows, {}, pose_by_id=poses, preview=True)
        self.assertTrue(any(c.endswith("predict-temporal --preview") for _, c in tt_no_ox), tt_no_ox)
        self.assertFalse(any("--use-onnx" in c for _, c in tt_no_ox), tt_no_ox)

    def test_render_embeds_cached_predictions_speed_default_and_bulk_dialog(self):
        sess_dir = self.data / "sessions" / self.active
        sess_dir.mkdir(parents=True)
        row = dict(
            id="r1", session_id=self.active, day="2026-12-16", movement="Deadlift",
            start_sec=0.0, end_sec=1.0, seconds=1.0, clip=f"sessions/{self.active}/clips/r00001.mp4",
            black_frames_10fps=0, **{f"video_{i}": 0.125 for i in range(8)}, **dict.fromkeys(features.ACC),
        )
        run.write(sess_dir / "rows.json", [row])
        run.write(sess_dir / "pose_index.json", {
            "version": 1,
            "clips": {"r1": dict(pose_file=f"sessions/{self.active}/poses/r00001.npz", target_coverage=0.95)},
            "bouts": {},
        })
        (self.data / "models").mkdir(exist_ok=True)
        pose_file = f"sessions/{self.active}/poses/r00001.npz"
        (sess_dir / "poses").mkdir(parents=True, exist_ok=True)
        (self.data / pose_file).write_bytes(b"npz-stub")
        prev_meta = {
            "feature_version": 2,
            "classes": ["Deadlift", "Squat"],
            "artifacts": {"pt": "temporal_preview.pt", "onnx": ""},
            "config": {"preprocess_version": 2, "pose_channels": 87, "acc_channels": 5, "min_coverage": 0.2},
        }
        (self.data / "models/temporal_preview.pt").write_bytes(b"pt-stub")
        run.write(self.data / "models/temporal_preview.json", prev_meta)
        pose_idx = {"r1": dict(pose_file=pose_file, target_coverage=0.95)}
        fp = run._prediction_cache_fingerprint("preview", prev_meta, self.data, self.data / "models", [row], pose_idx)
        run.write(self.data / "models/temporal_predictions.json", {
            "version": 3,
            "model_mode": "preview",
            "model_classes": ["Deadlift", "Squat"],
            "fingerprint": fp,
            "predictions": {
                "r1": {"pred": "Squat", "conf": 0.88, "top2": "Deadlift", "top2_conf": 0.12, "trained": False},
            },
        })
        cat = {
            self.active: dict(
                session_id=self.active, day="2026-12-16", title="PredTest", sort=1,
                source="history", status="ready", count=1, note="ok",
            ),
        }
        with patch.dict("sys.modules", {"temporal": None}):
            run.render(self.data, cat)

        html = (self.data / "review.html").read_text()
        self.assertNotIn("__PRED_META__", html)
        self.assertIn('<option value="1" selected>1배</option>', html)
        self.assertIn('<option value="1.5">1.5배</option>', html)
        self.assertIn('<option value="2">2배</option>', html)
        self.assertIn('<dialog id="bulk-dialog"', html)
        self.assertIn('"mode": "preview"', html)
        self.assertIn('"pred_movement": "Squat"', html)

        self.assertNotIn("pred_movement", (self.data / "features.csv").read_text())
        self.assertNotIn("pred_movement", (self.data / "manifest.jsonl").read_text())

        # N09: stdlib fallback refuses stale cache after input pose file is deleted.
        (self.data / pose_file).unlink()
        with patch.dict("sys.modules", {"temporal": None}):
            run.render(self.data, cat)
        self.assertNotIn('"pred_movement": "Squat"', (self.data / "review.html").read_text())

    def test_counter_cli_delegation_missing_poses_status_and_next_steps(self):
        root = self.data / "cnt_root"
        prof = root / "1"
        sess_dir = prof / "sessions" / self.active
        sess_dir.mkdir(parents=True)
        run.write(sess_dir / "rows.json", [dict(
            id="r1", session_id=self.active, day="2026-12-16", movement="Squat",
            start_sec=1.0, end_sec=2.0, seconds=1.0, clip=f"sessions/{self.active}/clips/r00001.mp4",
            black_frames_10fps=0, **{f"video_{i}": 0.125 for i in range(8)}, **dict.fromkeys(features.ACC),
        )])
        run.write(sess_dir / "bouts.json", {
            "bouts": [{"id": "b00001", "clip": f"sessions/{self.active}/bouts/b00001.mp4", "rep_events": []}],
        })
        cat = {
            self.active: dict(
                session_id=self.active, day="2026-12-16", title="CntTest", sort=1,
                source="history", status="ready", count=1, note="ok",
            ),
        }
        run.write(prof / "catalog.json", cat)

        fake_counter = Mock()
        with patch.object(run, "DATA", root), patch.dict("sys.modules", {"counter": fake_counter}):
            with patch("sys.argv", ["run.py", "train-counter"]):
                with self.assertRaises(sources.SourceError) as ctx:
                    run.main()
            self.assertIn("pose --include-bouts", str(ctx.exception))

        # Now add bout pose index and test train-counter + count-bout delegation.
        run.write(sess_dir / "pose_index.json", {
            "version": 1,
            "clips": {},
            "bouts": {"b00001": {"pose_file": f"sessions/{self.active}/poses/bouts/b00001.npz"}},
        })
        (prof / "models").mkdir(exist_ok=True)
        run.write(prof / "models/counter_reviewed.json", {
            "classes": ["Rest", "Squat"],
            "trained_bout_ids": [f"{self.active}:b00001"],
            "artifacts": {"pt": "counter_reviewed.pt", "onnx": "counter_reviewed.onnx"},
            "evaluation": {"cross_day_group_kfold": {"evaluated": True, "rep_mae": 0.5, "timing_f1": 0.9}},
        })
        (prof / "models/counter_reviewed.onnx").write_bytes(b"ox")
        run.write(prof / "models/counter_preview.json", {
            "classes": ["Rest", "Squat"],
            "trained_bout_ids": [],
            "artifacts": {"pt": "counter_preview.pt", "onnx": ""},
        })
        fake_counter.train_counter.return_value = {"path": str(prof / "models/counter_reviewed.json")}
        fake_counter.compute_bout_ownership.return_value = {"b00001": (0.0, 10.0, True)}
        fake_counter.predict_bout.return_value = {
            "segments": [{"movement": "Squat", "reps": 2, "density_reps": 1.9, "start_sec": 1.0, "end_sec": 4.0}],
            "totals_by_movement": {"Squat": 2},
            "total_reps": 2,
            "density_total_reps": 1.9,
            "has_acc": True,
            "backend": "onnx",
            "trained_state": "trained",
            "auto_totals": {"Squat": 2},
            "auto_total_reps": 2,
            "accepted_totals": {"Squat": 1},
            "accepted_total_reps": 1,
            "pending_reps": 1,
            "confirmed_records": [],
        }
        with patch.object(run, "DATA", root), patch.dict("sys.modules", {"counter": fake_counter}):
            buf = io.StringIO()
            with patch("sys.argv", ["run.py", "train-counter", "--epochs", "3", "--no-onnx"]), contextlib.redirect_stdout(buf):
                self.assertEqual(run.main(), 0)
            fake_counter.train_counter.assert_called_once()
            self.assertEqual(fake_counter.train_counter.call_args.kwargs["epochs"], 3)
            self.assertFalse(fake_counter.train_counter.call_args.kwargs["export_onnx"])

            buf_cb = io.StringIO()
            with patch("sys.argv", ["run.py", "count-bout", "--use-onnx"]), contextlib.redirect_stdout(buf_cb):
                self.assertEqual(run.main(), 0)
            cb_out = buf_cb.getvalue()
            self.assertIn("b00001", cb_out)
            self.assertIn("Squat 2회", cb_out)
            self.assertIn("채택 1회 (미검수 1건·미확정, 후보 2회)", cb_out)
            self.assertIn("웹 확정 없음", cb_out)

            buf_st = io.StringIO()
            with patch("sys.argv", ["run.py", "status"]), contextlib.redirect_stdout(buf_st):
                self.assertEqual(run.main(), 0)
            self.assertIn("연속 카운터(TCN): 2종 · 1구간 반영", buf_st.getvalue())
            self.assertIn("rep MAE 0.50", buf_st.getvalue())

        tc_prev = run.next_steps("train-counter", 1, prof, cat, [], {}, pose_by_id={}, preview=True)
        self.assertTrue(any(c.endswith("count-bout --preview") for _, c in tc_prev), tc_prev)
        self.assertFalse(any("--use-onnx" in c for _, c in tc_prev), tc_prev)
        tc_rev = run.next_steps("train-counter", 1, prof, cat, [], {}, pose_by_id={}, preview=False)
        self.assertTrue(any("count-bout --use-onnx" in c for _, c in tc_rev), tc_rev)

    @unittest.skipUnless(shutil.which("node"), "Node.js required for review.html handler test")
    def test_review_html_bulk_accept_safety_and_empty_filter_vm(self):
        sess_dir = self.data / "sessions" / self.active
        sess_dir.mkdir(parents=True)
        base_row = dict(
            session_id=self.active, day="2026-12-16", start_sec=0.0, end_sec=1.0, seconds=1.0,
            black_frames_10fps=0, tracking_boxes=2,
            **{f"video_{i}": 0.125 for i in range(8)}, **dict.fromkeys(features.ACC),
        )
        rows = [
            dict(base_row, id="clean", movement="Squat", clip="sessions/x/clips/1.mp4", confirmation_status="confirmed_exact"),
            dict(base_row, id="broken_clip", movement="Squat", clip="sessions/x/clips/2.mp4", confirmation_status="confirmed_exact"),
            dict(base_row, id="incomplete", movement="Squat", clip="sessions/x/clips/3.mp4", confirmation_status="confirmed_incomplete"),
            dict(base_row, id="unknown_mov", movement="Box Jump", clip="sessions/x/clips/4.mp4", confirmation_status="unconfirmed"),
            dict(base_row, id="mismatch", movement="Squat", clip="sessions/x/clips/5.mp4", confirmation_status="unconfirmed"),
        ]
        run.write(sess_dir / "rows.json", rows)
        (sess_dir / "poses").mkdir(parents=True, exist_ok=True)
        pose_idx = {}
        for r in rows:
            pf = f"sessions/x/poses/{r['id']}.npz"
            (self.data / "sessions/x/poses").mkdir(parents=True, exist_ok=True)
            (self.data / pf).write_bytes(b"npz-stub")
            pose_idx[r["id"]] = {"pose_file": pf, "target_coverage": 0.9}
        run.write(sess_dir / "pose_index.json", {"version": 1, "clips": pose_idx, "bouts": {}})
        (self.data / "models").mkdir(exist_ok=True)
        prev_meta = {
            "feature_version": 2,
            "classes": ["Deadlift", "Squat"],
            "artifacts": {"pt": "temporal_preview.pt", "onnx": ""},
            "config": {"preprocess_version": 2, "pose_channels": 87, "acc_channels": 5, "min_coverage": 0.2},
        }
        (self.data / "models/temporal_preview.pt").write_bytes(b"pt-stub")
        run.write(self.data / "models/temporal_preview.json", prev_meta)
        fp = run._prediction_cache_fingerprint("preview", prev_meta, self.data, self.data / "models", rows, pose_idx)
        run.write(self.data / "models/temporal_predictions.json", {
            "version": 3,
            "model_mode": "preview",
            "model_classes": ["Deadlift", "Squat"],
            "fingerprint": fp,
            "predictions": {
                "clean": {"pred": "Squat", "conf": 0.95, "top2": "Deadlift", "top2_conf": 0.05, "trained": False},
                "broken_clip": {"pred": "Squat", "conf": 0.95, "top2": "Deadlift", "top2_conf": 0.05, "trained": False},
                "incomplete": {"pred": "Squat", "conf": 0.95, "top2": "Deadlift", "top2_conf": 0.05, "trained": False},
                "unknown_mov": {"pred": "Squat", "conf": 0.92, "top2": "Deadlift", "top2_conf": 0.08, "trained": False},
                "mismatch": {"pred": "Deadlift", "conf": 0.91, "top2": "Squat", "top2_conf": 0.09, "trained": False},
            },
        })
        cat = {
            self.active: dict(
                session_id=self.active, day="2026-12-16", title="SafetyVM", sort=1,
                source="history", status="ready", count=len(rows), note="ok",
            ),
        }
        with patch.dict("sys.modules", {"temporal": None}):
            run.render(self.data, cat)
        html = (self.data / "review.html").read_text(encoding="utf-8")
        script = html.split("<script>", 1)[1].split("</script>", 1)[0]
        driver = """
const vm = require('node:vm');
const els = new Map();
function mkEl(id) {
  const listeners = {};
  return {
    id, value: id.includes('filter') || id === 'state' ? 'all' : (id === 'speed' ? '1' : ''),
    textContent: '', className: '', style: {}, dataset: {}, options: [], children: [],
    hidden: false, disabled: false, checked: true, open: false, paused: true, returnValue: '',
    error: null, currentTime: 0, videoWidth: 100, videoHeight: 100, clientWidth: 100, clientHeight: 100,
    append(...nodes) { this.children.push(...nodes); },
    replaceChildren(...nodes) { this.children = [...nodes]; if (this.options) this.options = [...nodes]; },
    querySelector() { return null; },
    removeAttribute() {}, setAttribute() {}, blur() {}, focus() {}, load() {}, pause() {},
    play() { return Promise.resolve(); },
    getBoundingClientRect() { return { top: 0, bottom: 100, height: 100 }; },
    getContext() { return { setTransform() {}, clearRect() {}, save() {}, restore() {}, strokeRect() {}, setLineDash() {}, fillRect() {}, fillText() {}, measureText() { return { width: 10 }; } }; },
    addEventListener(type, fn) { (listeners[type] ||= []).push(fn); },
    dispatch(type) { for (const fn of (listeners[type] || [])) fn(); },
    showModal() { this.open = true; },
    close(val) { this.returnValue = val; this.open = false; this.dispatch('close'); },
  };
}
const getEl = id => { if (!els.has(id)) els.set(id, mkEl(id)); return els.get(id); };
const ctx = {
  console, Math, Number, String, Boolean, Array, Object, Set, Map, JSON, Date, Infinity, URL, Blob,
  Option: function(text, value) { return { textContent: text, value }; },
  document: {
    getElementById: getEl,
    createElement: tag => mkEl(tag),
    createTextNode: t => ({ textContent: t }),
    body: mkEl('body'),
  },
  window: { devicePixelRatio: 1, addEventListener() {} },
  confirm: () => true,
  setTimeout,
};
vm.createContext(ctx);
vm.runInContext(SCRIPT_SRC + '\\n;globalThis.__test = { decisions, brokenIds, filtered: () => filtered, current: () => current, show };', ctx);
// Mark clip 'broken_clip' as failing playback.
const brokenRow = ctx.__test.filtered().find(r => r.id === 'broken_clip');
ctx.__test.show(brokenRow, false);
getEl('video').error = { code: 4 };
getEl('video').onerror();
// Default bulk-accept (skip flagged checked): only 'clean' is accepted.
getEl('bulk-accept').onclick();
const previewDefault = getEl('bulk-target').textContent;
getEl('bulk-dialog').close('confirm');
const afterDefault = Object.fromEntries(ctx.__test.decisions);
// Uncheck skip-flagged: incomplete/unknown/mismatch can accept, broken_clip MUST remain pending.
getEl('bulk-accept').onclick();
getEl('bulk-skip-flagged').checked = false;
getEl('bulk-skip-flagged').onchange();
const previewUnchecked = getEl('bulk-target').textContent;
getEl('bulk-dialog').close('confirm');
const afterUnchecked = Object.fromEntries(ctx.__test.decisions);
// Reset 'broken_clip' -> stays pending; filter sessions to 'trained' (0 visible sessions).
getEl('session-filter').value = 'trained';
getEl('session-filter').onchange({ target: getEl('session-filter') });
const emptyDisabled = getEl('bulk-accept').disabled;
const emptyFilteredLen = ctx.__test.filtered().length;
getEl('bulk-accept').onclick();
getEl('bulk-dialog').close('confirm');
const afterEmpty = Object.fromEntries(ctx.__test.decisions);
console.log(JSON.stringify({ previewDefault, afterDefault, previewUnchecked, afterUnchecked, emptyDisabled, emptyFilteredLen, afterEmpty }));
""".replace("SCRIPT_SRC", json.dumps(script))
        proc = subprocess.run(["node", "-e", driver], check=True, capture_output=True, text=True)
        res = json.loads(proc.stdout.strip())
        self.assertIn("실제 채택 대상: 1개", res["previewDefault"])
        self.assertEqual(res["afterDefault"]["clean"], "accept")
        for skipped_id in ("broken_clip", "incomplete", "unknown_mov", "mismatch"):
            self.assertEqual(res["afterDefault"][skipped_id], "pending", f"should skip {skipped_id}")
        self.assertEqual(res["afterUnchecked"]["broken_clip"], "pending")
        self.assertEqual(res["afterUnchecked"]["incomplete"], "accept")
        self.assertTrue(res["emptyDisabled"])
        self.assertEqual(res["emptyFilteredLen"], 0)
        self.assertEqual(res["afterEmpty"]["broken_clip"], "pending")

    def test_r03_relabel_stale_r04_upgrade_empty_reps_and_r06_import_render_order(self):
        # R04: allow_upgrade=True raises SourceError when API returns empty reps instead of marking skipped.
        self.api.analysis = Mock(return_value=(dict(clock="media", intervals=[]), [], {}))
        item = dict(session_id=self.active, day="2026-12-16", title="KeepReady", sort=1, source="history", status="ready", count=1, note="v1")
        with self.assertRaises(sources.SourceError):
            run.process(item, 1, self.api, self.data, allow_upgrade=True)
        self.assertEqual(item["status"], "ready")

        # R06: first two-class import renders review.html AFTER learn.train so status is immediately 'trained'.
        root = self.data / "r06_root"
        prof = root / "1"
        sess_dir = prof / "sessions" / self.active
        sess_dir.mkdir(parents=True)
        r1 = dict(
            id="s1", session_id=self.active, day="2026-12-16", movement="Squat",
            start_sec=0.0, end_sec=1.0, seconds=1.0, clip="sessions/x/clips/1.mp4",
            black_frames_10fps=0, **{f"video_{i}": float(i == 0) for i in range(8)}, **dict.fromkeys(features.ACC),
        )
        r2 = dict(r1, id="s2", movement="Deadlift", **{f"video_{i}": float(i == 1) for i in range(8)})
        run.write(sess_dir / "rows.json", [r1, r2])
        run.write(prof / "catalog.json", {
            self.active: dict(session_id=self.active, day="2026-12-16", title="R06", sort=1, source="history", status="ready", count=2, note="ok"),
        })
        dec_file = self.data / "in_dec.json"
        run.write(dec_file, {"version": 2, "decisions": {"s1": "accept", "s2": "accept"}})
        with patch.object(run, "DATA", root):
            buf = io.StringIO()
            with patch("sys.argv", ["run.py", "import", str(dec_file)]), contextlib.redirect_stdout(buf):
                self.assertEqual(run.main(), 0)
            self.assertIn('"train_status_code": "trained"', (prof / "review.html").read_text())

            # R03: relabel s2 Deadlift -> Squat (1 class left -> train skipped, old model preserved, status NOT latest).
            run.write(prof / "relabels.json", {"s2": "Squat"})
            buf_st = io.StringIO()
            with patch("sys.argv", ["run.py", "train"]), contextlib.redirect_stdout(buf_st):
                self.assertEqual(run.main(), 0)
            self.assertIn("기존 파일은 유지", buf_st.getvalue())
            buf_s = io.StringIO()
            with patch("sys.argv", ["run.py", "status"]), contextlib.redirect_stdout(buf_s):
                self.assertEqual(run.main(), 0)
            self.assertIn("모델 상태: 재학습필요", buf_s.getvalue())
            self.assertIn("판정변경(재학습필요)", buf_s.getvalue())

    def test_legacy_temporal_model_and_non_runtime_ort_error_do_not_crash_render_or_status(self):
        class FakeOrtInvalidArgument(Exception):
            pass

        root = self.data / "legacy_root"
        prof = root / "1"
        sess_dir = prof / "sessions" / self.active
        sess_dir.mkdir(parents=True)
        rows = [
            dict(
                id="r1", session_id=self.active, day="2026-12-16", movement="Squat",
                start_sec=0.0, end_sec=1.0, seconds=1.0, clip="sessions/x/clips/r1.mp4",
                black_frames_10fps=0, **{f"video_{i}": float(i == 0) for i in range(8)}, **dict.fromkeys(features.ACC),
            ),
            dict(
                id="r2", session_id=self.active, day="2026-12-16", movement="Deadlift",
                start_sec=2.0, end_sec=3.0, seconds=1.0, clip="sessions/x/clips/r2.mp4",
                black_frames_10fps=0, **{f"video_{i}": float(i == 1) for i in range(8)}, **dict.fromkeys(features.ACC),
            ),
        ]
        run.write(sess_dir / "rows.json", rows)
        run.write(sess_dir / "source.json", {"schema_version": 2})
        run.write(prof / "decisions.json", {"r1": "accept", "r2": "accept"})
        (sess_dir / "poses").mkdir(parents=True)
        pose_idx = {}
        for r in rows:
            pf = f"sessions/{self.active}/poses/{r['id']}.npz"
            (prof / pf).write_bytes(b"npz-stub")
            pose_idx[r["id"]] = {"pose_file": pf, "target_coverage": 0.9, "frames": 30}
        run.write(sess_dir / "pose_index.json", {"version": 1, "clips": pose_idx, "bouts": {}})
        cat = {
            self.active: dict(
                session_id=self.active, day="2026-12-16", title="LegacyTest", sort=1,
                source="history", status="ready", count=2, note="ok",
            ),
        }
        run.write(prof / "catalog.json", cat)
        (prof / "models").mkdir(exist_ok=True)
        run.write(prof / "models/temporal_reviewed.json", {
            "classes": ["Deadlift", "Squat"],
            "trained_sample_ids": ["r1", "r2"],
            "config": {"pose_channels": 88, "acc_channels": 5},
        })

        # 1) Custom non-RuntimeError exception from temporal.predict_dataset is caught cleanly by render().
        fake_temporal = Mock()
        fake_temporal.predict_dataset.side_effect = FakeOrtInvalidArgument("Got: 87 Expected: 88")
        err_buf = io.StringIO()
        with patch.dict("sys.modules", {"temporal": fake_temporal}), contextlib.redirect_stderr(err_buf):
            run.render(prof, cat)
        self.assertIn("시계열 예측 캐시 갱신 생략", err_buf.getvalue())
        self.assertIn("Expected: 88", err_buf.getvalue())
        self.assertTrue((prof / "review.html").is_file())

        # 2) Pure-stdlib fallback also ignores cache for legacy v1 temporal metadata.
        legacy_meta = run.read(prof / "models/temporal_reviewed.json")
        fp = run._prediction_cache_fingerprint("reviewed", legacy_meta, prof, prof / "models", rows, pose_idx)
        run.write(prof / "models/temporal_predictions.json", {
            "version": 2,
            "model_mode": "reviewed",
            "model_classes": ["Deadlift", "Squat"],
            "fingerprint": fp,
            "predictions": {"r1": {"pred": "Deadlift", "conf": 0.9, "top2": "Squat", "top2_conf": 0.1, "trained": True}},
        })
        with patch.dict("sys.modules", {"temporal": None}):
            self.assertEqual(run._load_temporal_predictions(prof, rows, pose_idx), {})

        # 3) Legacy v1 temporal_reviewed.json triggers next_steps('status') and status warning.
        dec_rows = [dict(r, decision="accept") for r in rows]
        st_steps = run.next_steps("status", 1, prof, cat, dec_rows, {}, pose_by_id=pose_idx)
        self.assertTrue(any("train-temporal" in c for _, c in st_steps), st_steps)

        out_buf = io.StringIO()
        with patch.object(run, "DATA", root), patch.dict("sys.modules", {"temporal": None}):
            with patch("sys.argv", ["run.py", "status"]), contextlib.redirect_stdout(out_buf):
                self.assertEqual(run.main(), 0)
        self.assertIn("구버전(train-temporal 재학습 필요)", out_buf.getvalue())

    def test_n04_npz_core_stats_n10_single_bout_scope_and_r03_status(self):
        import struct
        import zipfile

        def _make_npy_bytes(descr, shape, fmt, values):
            hdr = str({"descr": descr, "fortran_order": False, "shape": shape}).encode("latin1")
            pad = (16 - ((10 + len(hdr) + 1) % 16)) % 16
            hdr_full = hdr + b" " * pad + b"\n"
            return b"\x93NUMPY\x01\x00" + struct.pack("<H", len(hdr_full)) + hdr_full + struct.pack(fmt, *values)

        # N04: pure-stdlib _npz_core_stats rejects clip whose core is 0% visible even when stale padded coverage=0.6.
        sess_dir = self.data / "sessions" / self.active
        (sess_dir / "poses").mkdir(parents=True, exist_ok=True)
        npz_path = sess_dir / "poses/hidden_core.npz"
        ft = [i / 10.0 for i in range(50)]
        pres = [t < 1.5 or t >= 3.5 for t in ft]
        with zipfile.ZipFile(npz_path, "w") as zf:
            zf.writestr("frame_times.npy", _make_npy_bytes("<f4", (50,), "<50f", ft))
            zf.writestr("target_present.npy", _make_npy_bytes("|b1", (50,), "50?", pres))
            zf.writestr("core_offset_start.npy", _make_npy_bytes("<f4", (), "<f", [1.5]))
            zf.writestr("core_offset_end.npy", _make_npy_bytes("<f4", (), "<f", [3.5]))
        self.assertEqual(run._npz_core_stats(npz_path, {}), (20, 0.0))
        cat = {
            self.active: dict(
                session_id=self.active, day="2026-12-16", title="Scope", sort=1,
                source="history", status="ready", count=1, note="ok",
            ),
        }
        rows_n04 = [
            dict(id="h1", session_id=self.active, day="2026-12-16", movement="Squat", decision="accept"),
            dict(id="h2", session_id=self.active, day="2026-12-16", movement="Deadlift", decision="accept"),
        ]
        poses_n04 = {
            "h1": {"pose_file": f"sessions/{self.active}/poses/hidden_core.npz", "target_coverage": 0.6, "frames": 50},
            "h2": {"pose_file": f"sessions/{self.active}/poses/missing.npz", "target_coverage": 0.9, "frames": 30},
        }
        steps_n04 = run.next_steps("status", 1, self.data, cat, rows_n04, {}, pose_by_id=poses_n04)
        self.assertFalse(any("train-temporal" in c for _, c in steps_n04), steps_n04)

        # N10: --bout excludes partially overlapping confirmed record from direct comparison.
        root = self.data / "n10_root"
        prof = root / "1"
        sdir = prof / "sessions" / self.active
        sdir.mkdir(parents=True)
        run.write(sdir / "rows.json", [dict(
            id="x1", session_id=self.active, day="2026-12-16", movement="Squat",
            start_sec=1.0, end_sec=2.0, seconds=1.0, clip=f"sessions/{self.active}/clips/x1.mp4",
            black_frames_10fps=0, **{f"video_{i}": 0.125 for i in range(8)}, **dict.fromkeys(features.ACC),
        )])
        conf_rec = {"id": 99, "movement": "Squat", "outcome": "completed", "reps": 2, "start_sec": 0.0, "end_sec": 200.0}
        run.write(sdir / "bouts.json", {
            "bouts": [
                {"id": "b00001", "start_sec": 0.0, "end_sec": 102.5, "owner_start_sec": 0.0, "owner_end_sec": 100.0, "clip": "b1.mp4", "rep_events": [], "confirmed_records": [conf_rec]},
                {"id": "b00002", "start_sec": 97.5, "end_sec": 200.0, "owner_start_sec": 100.0, "owner_end_sec": 200.0, "clip": "b2.mp4", "rep_events": [], "confirmed_records": [conf_rec]},
            ],
        })
        run.write(sdir / "pose_index.json", {
            "version": 1, "clips": {},
            "bouts": {"b00001": {"pose_file": "b1.npz"}, "b00002": {"pose_file": "b2.npz"}},
        })
        run.write(prof / "catalog.json", cat)
        (prof / "models").mkdir(exist_ok=True)
        run.write(prof / "models/counter_reviewed.json", {"classes": ["Rest", "Squat"], "trained_bout_ids": []})
        fake_counter = Mock()
        fake_counter.compute_bout_ownership.return_value = {"b00001": (0.0, 100.0, False), "b00002": (100.0, 200.0, True)}
        fake_counter.predict_bout.side_effect = [
            {
                "segments": [], "totals_by_movement": {"Squat": 1}, "total_reps": 1, "has_acc": False,
                "backend": "torch", "trained_state": "untrained", "auto_totals": {"Squat": 1},
                "accepted_totals": {"Squat": 1}, "pending_reps": 0, "confirmed_records": [conf_rec],
            },
            {
                "segments": [], "totals_by_movement": {"Squat": 1}, "total_reps": 1, "has_acc": False,
                "backend": "torch", "trained_state": "untrained", "auto_totals": {"Squat": 1},
                "accepted_totals": {"Squat": 1}, "pending_reps": 0, "confirmed_records": [conf_rec],
            },
        ]
        with patch.object(run, "DATA", root), patch.dict("sys.modules", {"counter": fake_counter}):
            b_single = io.StringIO()
            with patch("sys.argv", ["run.py", "count-bout", "--bout", "b00001"]), contextlib.redirect_stdout(b_single):
                self.assertEqual(run.main(), 0)
            out_single = b_single.getvalue()
            self.assertIn("구간 합계 (b00001, 0.0-100.0s)", out_single)
            self.assertIn("웹 확정 없음", out_single)
            self.assertIn("부분 겹침 웹 확정(직접 비교 제외): Squat 2회(0.0-200.0s)", out_single)

            fake_counter.predict_bout.side_effect = [
                {
                    "segments": [], "totals_by_movement": {"Squat": 1}, "total_reps": 1, "has_acc": False,
                    "backend": "torch", "trained_state": "untrained", "auto_totals": {"Squat": 1},
                    "accepted_totals": {"Squat": 1}, "pending_reps": 0, "confirmed_records": [conf_rec],
                },
                {
                    "segments": [], "totals_by_movement": {"Squat": 1}, "total_reps": 1, "has_acc": False,
                    "backend": "torch", "trained_state": "untrained", "auto_totals": {"Squat": 1},
                    "accepted_totals": {"Squat": 1}, "pending_reps": 0, "confirmed_records": [conf_rec],
                },
            ]
            b_full = io.StringIO()
            with patch("sys.argv", ["run.py", "count-bout"]), contextlib.redirect_stdout(b_full):
                self.assertEqual(run.main(), 0)
            self.assertIn("세션 합계 (2구간)", b_full.getvalue())
            self.assertIn("웹 확정 {'Squat': 2}", b_full.getvalue())

    @unittest.skipUnless(shutil.which("node"), "Node.js required for review.html handler test")
    def test_review_html_c01_relabel_reset_c03_filter_advance_and_c05_undo_vm(self):
        s_a = "WOD-20261218-01AAA000000000000000000001"
        s_b = "WOD-20261217-01BBB000000000000000000002"
        s_c = "WOD-20261216-01CCC000000000000000000003"
        base_row = dict(
            start_sec=0.0, end_sec=1.0, seconds=1.0, black_frames_10fps=0,
            **{f"video_{i}": 0.125 for i in range(8)}, **dict.fromkeys(features.ACC),
        )
        cat = {}
        for sid, day, title, sort_v, rows in (
            (s_a, "2026-12-18", "WarnA", 3, [
                dict(base_row, id="a1", session_id=s_a, day="2026-12-18", movement="Squat", clip="a1.mp4", confirmation_status="confirmed_incomplete", tracking_boxes=1, sample_kind="rep"),
                dict(base_row, id="a2", session_id=s_a, day="2026-12-18", movement="Squat", clip="a2.mp4", confirmation_status="confirmed_exact", tracking_boxes=1, sample_kind="rep"),
                dict(base_row, id="a3", session_id=s_a, day="2026-12-18", movement="Squat", clip="a3.mp4", confirmation_status="confirmed_exact", tracking_boxes=1, sample_kind="rep"),
                dict(base_row, id="a4", session_id=s_a, day="2026-12-18", movement="Squat", clip="a4.mp4", confirmation_status="confirmed_exact", tracking_boxes=1, sample_kind="rep"),
                dict(base_row, id="a5", session_id=s_a, day="2026-12-18", movement="Squat", clip="a5.mp4", confirmation_status="confirmed_exact", tracking_boxes=1, sample_kind="rep"),
            ]),
            (s_b, "2026-12-17", "CleanB", 2, [
                dict(base_row, id="b1", session_id=s_b, day="2026-12-17", movement="Deadlift", clip="b1.mp4", confirmation_status="confirmed_exact", tracking_boxes=1, sample_kind="rep"),
            ]),
            (s_c, "2026-12-16", "WarnC", 1, [
                dict(base_row, id="c1", session_id=s_c, day="2026-12-16", movement="Squat", clip="c1.mp4", confirmation_status="confirmed_incomplete", tracking_boxes=1, sample_kind="rep"),
            ]),
        ):
            sd = self.data / "sessions" / sid
            sd.mkdir(parents=True, exist_ok=True)
            run.write(sd / "rows.json", rows)
            cat[sid] = dict(session_id=sid, day=day, title=title, sort=sort_v, source="history", status="ready", count=len(rows), note="ok")
        # C01: Simulate previously imported Squat -> Rest relabel and reload.
        run.write(self.data / "decisions.json", {"a2": "accept"})
        run.write(self.data / "relabels.json", {"a1": "Rest"})
        run.render(self.data, cat)
        html = (self.data / "review.html").read_text(encoding="utf-8")
        script = html.split("<script>", 1)[1].split("</script>", 1)[0]
        driver = """
const vm = require('node:vm');
const els = new Map();
function mkEl(id) {
  const listeners = {};
  return {
    id, value: id.includes('filter') || id === 'state' ? 'all' : (id === 'speed' ? '1' : ''),
    textContent: '', className: '', style: {}, dataset: {}, options: [], children: [],
    hidden: false, disabled: false, checked: true, open: false, paused: true, returnValue: '',
    error: null, currentTime: 0, videoWidth: 100, videoHeight: 100, clientWidth: 100, clientHeight: 100,
    append(...nodes) { this.children.push(...nodes); },
    replaceChildren(...nodes) { this.children = [...nodes]; if (this.options) this.options = [...nodes]; },
    querySelector(sel) {
      if (sel.startsWith('[data-idx="')) {
        const idx = sel.slice(11, -2);
        return this.children.find(c => c.dataset && c.dataset.idx === idx) || null;
      }
      return null;
    },
    removeAttribute() {}, setAttribute() {}, blur() {}, focus() {}, load() {}, pause() {},
    play() { return Promise.resolve(); },
    getBoundingClientRect() { return { top: 0, bottom: 100, height: 100 }; },
    getContext() { return { setTransform() {}, clearRect() {}, save() {}, restore() {}, strokeRect() {}, setLineDash() {}, fillRect() {}, fillText() {}, measureText() { return { width: 10 }; } }; },
    addEventListener(type, fn) { (listeners[type] ||= []).push(fn); },
    dispatch(type) { for (const fn of (listeners[type] || [])) fn(); },
    showModal() { this.open = true; },
    close(val) { this.returnValue = val; this.open = false; this.dispatch('close'); },
  };
}
const getEl = id => { if (!els.has(id)) els.set(id, mkEl(id)); return els.get(id); };
const ctx = {
  console, Math, Number, String, Boolean, Array, Object, Set, Map, JSON, Date, Infinity, URL, Blob,
  Option: function(text, value) { return { textContent: text, value }; },
  document: {
    getElementById: getEl,
    createElement: tag => mkEl(tag),
    createTextNode: t => ({ textContent: t }),
    body: mkEl('body'),
  },
  window: { devicePixelRatio: 1, addEventListener() {} },
  confirm: () => true,
  setTimeout,
};
vm.createContext(ctx);
vm.runInContext(SCRIPT_SRC + '\\n;globalThis.__t = { sessions, isRest, decisions, relabels, sessionIndex: () => sessionIndex, selectSession };', ctx);
// C01: a1 starts as Rest (from relabel), resetting returns title/cue/isRest to Squat!
const a1 = ctx.__t.sessions[0].rows[0];
const restBefore = ctx.__t.isRest(a1);
getEl('relabel-reset').onclick();
const restAfter = ctx.__t.isRest(a1);
const titleAfter = getEl('title').textContent;
const cueAfter = getEl('cue-title').textContent;
// C05: Bulk-accept pending in A(0), switch to B(1), undo -> A sidebar refreshes to 2 / 5 (a2 accepted, a1/a3-a5 reverted).
getEl('bulk-accept').onclick();
getEl('bulk-skip-flagged').checked = false;
getEl('bulk-skip-flagged').onchange();
getEl('bulk-dialog').close('confirm');
const aProgressAfterBulk = getEl('sessions').children[0].children[2].textContent;
ctx.__t.selectSession(1);
getEl('undo-bulk').onclick();
const aProgressAfterUndo = getEl('sessions').children[0].children[2].textContent;
// C03: Under session-filter='warn' (state='all'), finishing A's remaining pending clips skips hidden B(1) -> lands on C(2).
getEl('session-filter').value = 'warn';
getEl('session-filter').onchange({ target: getEl('session-filter') });
ctx.__t.selectSession(0);
for (let i = 0; i < 4; i++) getEl('accept').onclick();
const afterWarnAdvance = ctx.__t.sessionIndex();
console.log(JSON.stringify({ restBefore, restAfter, titleAfter, cueAfter, afterWarnAdvance, aProgressAfterBulk, aProgressAfterUndo }));
""".replace("SCRIPT_SRC", json.dumps(script))
        proc = subprocess.run(["node", "-e", driver], check=True, capture_output=True, text=True)
        res = json.loads(proc.stdout.strip())
        self.assertTrue(res["restBefore"])
        self.assertFalse(res["restAfter"])
        self.assertEqual(res["titleAfter"], "Squat")
        self.assertIn("표시된 동작을 한 번", res["cueAfter"])
        self.assertEqual(res["afterWarnAdvance"], 2)
        self.assertEqual(res["aProgressAfterBulk"], "5 / 5 검토")
        self.assertEqual(res["aProgressAfterUndo"], "1 / 5 검토")

    def test_decisions_lock_coordinates_with_import_and_allows_pipeline_lock(self):
        sess_dir = self.data / "sessions" / self.active
        sess_dir.mkdir(parents=True)
        row = dict(
            id="r1", session_id=self.active, day="2026-12-16", movement="Squat",
            start_sec=0.0, end_sec=1.0, seconds=1.0, clip=f"sessions/{self.active}/clips/r1.mp4",
            black_frames_10fps=0, **{f"video_{i}": 0.125 for i in range(8)}, **dict.fromkeys(features.ACC),
        )
        run.write(sess_dir / "rows.json", [row])
        cat = {self.active: dict(session_id=self.active, day="2026-12-16", status="ready", sort=1, count=1, note="ok")}
        dec_file = self.data / "motion-decisions.json"
        run.write(dec_file, {"version": 2, "decisions": {"r1": "accept"}})

        # Holding pipeline .lock must NOT block _decisions_lock or commit_decisions.
        with (self.data / ".lock").open("a") as p_lock:
            fcntl.flock(p_lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            try:
                run.commit_decisions(self.data, cat, dec_file, replace=False)
                self.assertEqual(run.read(self.data / "decisions.json").get("r1"), "accept")
            finally:
                fcntl.flock(p_lock, fcntl.LOCK_UN)

        # Holding .decisions.lock must cause _decisions_lock to time out with SourceError.
        with (self.data / ".decisions.lock").open("a") as d_lock:
            fcntl.flock(d_lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            try:
                with self.assertRaises(sources.SourceError):
                    with run._decisions_lock(self.data, timeout=0.05):
                        pass
            finally:
                fcntl.flock(d_lock, fcntl.LOCK_UN)

        # Once .decisions.lock is released, commit_decisions succeeds again.
        run.write(dec_file, {"version": 2, "decisions": {"r1": "reject"}})
        run.commit_decisions(self.data, cat, dec_file, replace=True)
        self.assertEqual(run.read(self.data / "decisions.json").get("r1"), "reject")

    def test_n02_repair_v2_bouts_and_n04_truncated_npz_core_stats(self):
        # N02: repair_v2_bouts via sync --upgrade-v2 --offline restores omitted overlapping rep_events
        # without touching rows.json IDs, decisions.json, or relabels.json.
        sess_dir = self.data / "sessions" / self.active
        sess_dir.mkdir(parents=True)
        rows = [
            dict(id="r1", session_id=self.active, day="2026-12-16", movement="Squat", sample_kind="rep",
                 start_sec=90.0, end_sec=92.0, seconds=2.0, clip="r1.mp4", black_frames_10fps=0,
                 **{f"video_{i}": 0.125 for i in range(8)}, **dict.fromkeys(features.ACC)),
            dict(id="r2", session_id=self.active, day="2026-12-16", movement="Squat", sample_kind="rep",
                 start_sec=95.0, end_sec=103.0, seconds=8.0, clip="r2.mp4", black_frames_10fps=0,
                 **{f"video_{i}": 0.125 for i in range(8)}, **dict.fromkeys(features.ACC)),
            dict(id="r3", session_id=self.active, day="2026-12-16", movement="Deadlift", sample_kind="rep",
                 start_sec=99.0, end_sec=101.0, seconds=2.0, clip="r3.mp4", black_frames_10fps=0,
                 **{f"video_{i}": 0.125 for i in range(8)}, **dict.fromkeys(features.ACC)),
            dict(id="rest1", session_id=self.active, day="2026-12-16", movement="Rest", sample_kind="rest",
                 rest_source="observed_rest", start_sec=80.0, end_sec=85.0, seconds=5.0, clip="rest1.mp4", black_frames_10fps=0,
                 **{f"video_{i}": 0.125 for i in range(8)}, **dict.fromkeys(features.ACC)),
        ]
        run.write(sess_dir / "rows.json", rows)
        run.write(sess_dir / "source.json", {"schema_version": 2, "session_id": self.active})
        run.write(sess_dir / "bouts.json", {
            "version": 1,
            "bouts": [{
                "id": "b00001", "start_sec": 0.0, "end_sec": 102.5, "clip_start_sec": 0.0, "clip_end_sec": 104.5,
                "owner_start_sec": 0.0, "owner_end_sec": 100.0, "movements": ["Squat"],
                "rep_events": [dict(movement="Squat", start_sec=90.0, end_sec=92.0, local_start_sec=90.0, local_end_sec=92.0)],
            }],
        })
        dec_bytes = json.dumps({"r1": "accept", "r2": "accept", "r3": "reject"})
        rel_bytes = json.dumps({"r2": "Front Squat"})
        (self.data / "decisions.json").write_text(dec_bytes, encoding="utf-8")
        (self.data / "relabels.json").write_text(rel_bytes, encoding="utf-8")
        rows_bytes_before = (sess_dir / "rows.json").read_bytes()
        cat = {self.active: dict(session_id=self.active, day="2026-12-16", status="ready", sort=1, count=4, note="ok", source="history")}
        args = argparse.Namespace(offline=True, limit=None, retry=False, profile=1, no_bouts=False, upgrade_v2=True)
        with patch.object(sources, "replays", return_value={}), contextlib.redirect_stdout(io.StringIO()):
            run.sync(self.data, cat, args)
        repaired_bout = run.read(sess_dir / "bouts.json")["bouts"][0]
        self.assertEqual([(e["start_sec"], e["end_sec"]) for e in repaired_bout["rep_events"]], [(90.0, 92.0), (95.0, 103.0), (99.0, 101.0)])
        self.assertEqual(repaired_bout["movements"], ["Squat", "Deadlift"])
        self.assertEqual((sess_dir / "rows.json").read_bytes(), rows_bytes_before)
        self.assertEqual((self.data / "decisions.json").read_text(encoding="utf-8"), dec_bytes)
        self.assertEqual((self.data / "relabels.json").read_text(encoding="utf-8"), rel_bytes)

        # N04: truncated .npz with explicit core [1.5, 3.5) returns (0, 0.0); legacy core 0..0 falls back to full clip.
        import struct, zipfile
        def _npy_1d(vals, descr, fmt):
            body = b"".join(struct.pack(fmt, v) for v in vals)
            hdr = ("{'descr': '" + descr + "', 'fortran_order': False, 'shape': (" + str(len(vals)) + ",), }").encode("latin1")
            pad = (16 - ((10 + len(hdr) + 1) % 16)) % 16
            hdr = hdr + b" " * pad + b"\n"
            return b"\x93NUMPY\x01\x00" + struct.pack("<H", len(hdr)) + hdr + body

        trunc_npz = self.data / "trunc.npz"
        ft = [i / 30.0 for i in range(30)]
        pres = [True] * 30
        with zipfile.ZipFile(trunc_npz, "w") as zf:
            zf.writestr("frame_times.npy", _npy_1d(ft, "<f4", "<f"))
            zf.writestr("target_present.npy", _npy_1d(pres, "|b1", "?"))
            zf.writestr("core_offset_start.npy", _npy_1d([1.5], "<f4", "<f"))
            zf.writestr("core_offset_end.npy", _npy_1d([3.5], "<f4", "<f"))
        self.assertEqual(run._npz_core_stats(trunc_npz, {}), (0, 0.0))

        legacy_npz = self.data / "legacy.npz"
        with zipfile.ZipFile(legacy_npz, "w") as zf:
            zf.writestr("frame_times.npy", _npy_1d(ft, "<f4", "<f"))
            zf.writestr("target_present.npy", _npy_1d(pres, "|b1", "?"))
        self.assertEqual(run._npz_core_stats(legacy_npz, {}), (30, 1.0))

    def test_sync_targeted_sessions_and_validation(self):
        s1 = "WOD-20261210-01M9HBMAM2QNBS3GXPVEM7K6DQ"
        s2 = "WOD-20261023-01M5K6E1XJGMRYKYT3VB70TH1T"
        s3 = "WOD-20261204-01M8ZBATTKJ75R0SGJZPJ3ZQWK"
        cat = {
            s1: dict(session_id=s1, day="2026-12-10", status="queued", sort=100, count=0, note="", title="Holleyman", source="history"),
            s2: dict(session_id=s2, day="2026-10-23", status="queued", sort=90, count=0, note="", title="Annie", source="history"),
            s3: dict(session_id=s3, day="2026-12-04", status="queued", sort=95, count=0, note="", title="Jackie", source="history"),
        }
        self.api.history = Mock(return_value={})
        args = argparse.Namespace(offline=False, limit=None, retry=False, profile=1, sessions=[s2, s1, s2])
        with patch.object(run, "process") as mock_proc:
            self.assertFalse(run.sync(self.data, cat, args))
        self.assertEqual([c.args[0]["session_id"] for c in mock_proc.call_args_list], [s2, s1])

        # Reject foreign-profile and traversal session IDs.
        for bad_sid in ("P2-WOD-2026-10-29-08-20", "../other"):
            bad_args = argparse.Namespace(offline=True, limit=None, retry=False, profile=1, sessions=[bad_sid])
            with self.assertRaises(sources.SourceError):
                run.sync(self.data, dict(cat), bad_args)

        # Reject valid-format ID not present in catalog.
        missing_sid = "WOD-20261002-01M3X3RPDHC18PV7PDVBZD475C"
        miss_args = argparse.Namespace(offline=True, limit=None, retry=False, profile=1, sessions=[missing_sid])
        with self.assertRaises(sources.SourceError):
            run.sync(self.data, dict(cat), miss_args)

    def test_recommend_prioritizes_single_day_unlocks_greedily_and_handles_missing_core(self):
        import recommend

        rows = (
            [dict(movement="Double-under", decision="accept", day="2026-12-17") for _ in range(500)]
            + [dict(movement="Wallball Shot", decision="accept", day="2026-12-16") for _ in range(100)]
            + [dict(movement="Handstand Push-up", decision="accept", day="2026-12-15") for _ in range(35)]
            + [dict(movement="Power Clean", decision="accept", day="2026-12-15") for _ in range(25)]
            + [dict(movement="Deadlift", decision="accept", day="2026-12-14") for _ in range(40)]
            + [dict(movement="Rest", decision="accept", day="2026-12-14") for _ in range(20)]
        )
        cat = {
            "WOD-HOLL": dict(session_id="WOD-HOLL", day="2026-12-11", status="queued", sort=100, title="Holleyman"),
            "WOD-KELLY": dict(session_id="WOD-KELLY", day="2026-11-06", status="queued", sort=90, title="Kelly"),
            "WOD-ANNIE": dict(session_id="WOD-ANNIE", day="2026-10-23", status="queued", sort=80, title="Annie"),
            "WOD-DT": dict(session_id="WOD-DT", day="2026-10-02", status="queued", sort=70, title="DT: 5 Rounds For Time"),
            "WOD-JACKIE": dict(session_id="WOD-JACKIE", day="2026-12-04", status="queued", sort=95, title="Jackie"),
            "WOD-COND": dict(session_id="WOD-COND", day="2026-12-15", status="queued", sort=110, title="Conditioning"),
        }
        res = recommend.recommend_sessions(cat, rows, limit=6)
        order = [r["session_id"] for r in res["recommendations"]]
        # Holleyman unlocks 3 single-day movements at once.
        self.assertEqual(order[0], "WOD-HOLL")
        # After Holleyman gives Wallball Shot its 2nd day, DT and Annie rank ahead of Kelly.
        self.assertLess(order.index("WOD-DT"), order.index("WOD-KELLY"))
        self.assertLess(order.index("WOD-ANNIE"), order.index("WOD-KELLY"))
        # Jackie surfaces for missing core movements, and untitled Conditioning falls last.
        self.assertIn("WOD-JACKIE", order)
        self.assertEqual(order[-1], "WOD-COND")
        txt = recommend.format_recommendations(res, profile=1, cmd_count=3)
        self.assertIn("sync --session WOD-HOLL", txt)
        self.assertIn("pose --session WOD-HOLL --session WOD-DT --session WOD-ANNIE --include-bouts --fast --qa-per-session 0", txt)

        # Confirm "Jackie" does not trigger the "JACK" benchmark tag.
        movs_j, tags_j = recommend.infer_title_movements("Jackie")
        self.assertEqual(tags_j, ["Jackie"])
        self.assertIn("Thruster", movs_j)
        self.assertNotIn("KB Swing", movs_j)

    def _seed_ready_session_for_commit(self, sid, rows):
        sess_dir = self.data / "sessions" / sid
        sess_dir.mkdir(parents=True, exist_ok=True)
        run.write(sess_dir / "rows.json", rows)
        return {
            sid: dict(session_id=sid, day="2026-12-16", status="ready", sort=1, count=len(rows), note="ok", title="T", source="history"),
        }

    def test_e02_commit_and_samples_canonicalize_rest_variants_preserving_original(self):
        rows = [
            dict(id="r1", session_id=self.active, day="2026-12-16", movement="Squat", start_sec=0.0, end_sec=1.0, seconds=1.0, clip="r1.mp4", black_frames_10fps=0),
            dict(id="r2", session_id=self.active, day="2026-12-16", movement="Squat", start_sec=2.0, end_sec=3.0, seconds=1.0, clip="r2.mp4", black_frames_10fps=0),
        ]
        cat = self._seed_ready_session_for_commit(self.active, rows)
        imp = self.data / "imp.json"
        run.write(imp, {"version": 2, "decisions": {"r1": "accept", "r2": "accept"}, "relabels": {"r1": "휴식", "r2": "rest"}})
        run.commit_decisions(self.data, cat, imp, replace=False)
        saved_rel = run.read(self.data / "relabels.json")
        self.assertEqual(saved_rel, {"r1": "Rest", "r2": "Rest"})
        loaded = [r for _, b in run.samples(self.data, cat) for r in b]
        self.assertEqual([(r["movement"], r["original_movement"], r["sample_kind"]) for r in loaded], [
            ("Rest", "Squat", "rest"), ("Rest", "Squat", "rest"),
        ])

        # Legacy unnormalized "휴식" on disk is also canonicalized on read.
        run.write(self.data / "relabels.json", {"r1": "휴식"})
        loaded_leg = [r for _, b in run.samples(self.data, cat) for r in b]
        self.assertEqual(loaded_leg[0]["movement"], "Rest")
        self.assertEqual(loaded_leg[0]["original_movement"], "Squat")

    def test_e03_commit_decisions_rolls_back_relabels_on_decisions_write_failure(self):
        rows = [
            dict(id="r1", session_id=self.active, day="2026-12-16", movement="Squat", start_sec=0.0, end_sec=1.0, seconds=1.0, clip="r1.mp4", black_frames_10fps=0),
        ]
        cat = self._seed_ready_session_for_commit(self.active, rows)
        run.write(self.data / "decisions.json", {"r1": "accept"})
        run.write(self.data / "relabels.json", {})
        imp = self.data / "imp.json"
        run.write(imp, {"version": 2, "decisions": {"r1": "reject"}, "relabels": {"r1": "Deadlift"}})

        orig_write = run.write
        def fail_decisions(path, payload):
            if Path(path).name == "decisions.json":
                raise OSError("disk full")
            return orig_write(path, payload)

        with patch.object(run, "write", side_effect=fail_decisions):
            with self.assertRaises(OSError):
                run.commit_decisions(self.data, cat, imp, replace=True)
        self.assertEqual(run.read(self.data / "decisions.json"), {"r1": "accept"})
        self.assertEqual(run.read(self.data / "relabels.json"), {})

    def test_e04_commit_decisions_relabels_complete_clears_omitted_relabels_on_replace(self):
        rows = [
            dict(id="r1", session_id=self.active, day="2026-12-16", movement="Clean & Jerk", start_sec=0.0, end_sec=1.0, seconds=1.0, clip="r1.mp4", black_frames_10fps=0),
        ]
        cat = self._seed_ready_session_for_commit(self.active, rows)
        run.write(self.data / "decisions.json", {"r1": "reject"})
        run.write(self.data / "relabels.json", {"r1": "Deadlift"})
        backup = self.data / "backup.json"
        run.write(backup, {"version": 2, "decisions": {"r1": "accept"}, "relabels": {}, "relabels_complete": True})

        with self.assertRaises(sources.SourceError):
            run.commit_decisions(self.data, cat, backup, replace=False)
        run.commit_decisions(self.data, cat, backup, replace=True)
        self.assertEqual(run.read(self.data / "decisions.json"), {"r1": "accept"})
        self.assertEqual(run.read(self.data / "relabels.json"), {})

        # E04: non-boolean relabels_complete ("false") must be rejected without deleting existing relabels.
        run.write(self.data / "relabels.json", {"r1": "Deadlift"})
        bad_backup = self.data / "bad_backup.json"
        run.write(bad_backup, {"version": 2, "decisions": {"r1": "accept"}, "relabels": {}, "relabels_complete": "false"})
        with self.assertRaises(sources.SourceError):
            run.commit_decisions(self.data, cat, bad_backup, replace=True)
        self.assertEqual(run.read(self.data / "relabels.json"), {"r1": "Deadlift"})

    def test_e11_recommend_does_not_award_second_day_bonus_to_same_day_candidate(self):
        import recommend

        rows = [dict(movement="Deadlift", decision="accept", day="2026-12-10")]
        cat = {
            "WOD-SAME": dict(session_id="WOD-SAME", day="2026-12-10", status="queued", sort=200, title="Deadlift"),
            "WOD-OTHER": dict(session_id="WOD-OTHER", day="2026-10-23", status="queued", sort=100, title="Deadlift"),
        }
        res = recommend.recommend_sessions(cat, rows, limit=2)
        self.assertEqual(res["recommendations"][0]["session_id"], "WOD-OTHER")
        self.assertIn("2일차 확보", res["recommendations"][0]["reason"])
        self.assertNotIn("2일차 확보", res["recommendations"][1]["reason"])

    def test_e12_sync_targeted_session_ignores_unrelated_failed_exit_code(self):
        s_ok = "WOD-20261210-01M9HBMAM2QNBS3GXPVEM7K6DQ"
        s_fail = "WOD-20261023-01M5K6E1XJGMRYKYT3VB70TH1T"
        cat = {
            s_ok: dict(session_id=s_ok, day="2026-12-10", status="queued", sort=100, count=0, note="", title="Holleyman", source="history"),
            s_fail: dict(session_id=s_fail, day="2026-10-23", status="failed", sort=90, count=0, note="old error", title="Annie", source="history"),
        }
        self.api.history = Mock(return_value={})
        args = argparse.Namespace(offline=False, limit=None, retry=False, profile=1, sessions=[s_ok])

        def mark_ready(item, *_a, **_kw):
            item.update(status="ready", count=1, note="ok")
            sdir = self.data / "sessions" / item["session_id"]
            sdir.mkdir(parents=True, exist_ok=True)
            run.write(sdir / "rows.json", [
                dict(id="r1", session_id=item["session_id"], day=item["day"], movement="Squat",
                     start_sec=0.0, end_sec=1.0, seconds=1.0, clip="r1.mp4", black_frames_10fps=0,
                     **{f"video_{i}": 0.125 for i in range(8)}, **dict.fromkeys(features.ACC)),
            ])

        with patch.object(run, "process", side_effect=mark_ready):
            self.assertFalse(run.sync(self.data, cat, args))
        self.assertEqual(cat[s_ok]["status"], "ready")
        self.assertEqual(cat[s_fail]["status"], "failed")

    def test_d04_legacy_rest_only_temporal_cv_flagged_for_reeval_in_status_and_next_steps(self):
        rows = [
            dict(id="r1", session_id=self.active, day="2026-12-16", movement="Squat", decision="accept", start_sec=0.0, end_sec=1.0, seconds=1.0, clip="r1.mp4", black_frames_10fps=0),
            dict(id="r2", session_id=self.active, day="2026-12-16", movement="Deadlift", decision="accept", start_sec=2.0, end_sec=3.0, seconds=1.0, clip="r2.mp4", black_frames_10fps=0),
        ]
        cat = self._seed_ready_session_for_commit(self.active, rows)
        (self.data / "models").mkdir(exist_ok=True)
        run.write(self.data / "models/temporal_reviewed.json", {
            "feature_version": 2,
            "classes": ["Deadlift", "Squat"],
            "trained_sample_ids": ["r1", "r2"],
            "evaluation": {"cross_day_group_kfold": {"evaluated": True, "accuracy": 1.0, "macro_f1": 1.0, "exercise_scored": 0}},
            "config": {"preprocess_version": 2, "pose_channels": 87, "acc_channels": 5, "min_coverage": 0.2},
        })
        pose_idx = {"r1": {"pose_file": "p1.npz", "core_frames": 30, "target_coverage": 1.0}, "r2": {"pose_file": "p2.npz", "core_frames": 30, "target_coverage": 1.0}}
        steps = run.next_steps("status", 1, self.data, cat, rows, {}, pose_by_id=pose_idx)
        self.assertTrue(any("train-temporal" in cmd for _, cmd in steps))

    def test_n04_npz_core_stats_rejects_severely_truncated_two_frame_core(self):
        import struct, zipfile
        def _npy_1d(vals, descr, fmt):
            body = b"".join(struct.pack(fmt, v) for v in vals)
            hdr = ("{'descr': '" + descr + "', 'fortran_order': False, 'shape': (" + str(len(vals)) + ",), }").encode("latin1")
            pad = (16 - ((10 + len(hdr) + 1) % 16)) % 16
            hdr = hdr + b" " * pad + b"\n"
            return b"\x93NUMPY\x01\x00" + struct.pack("<H", len(hdr)) + hdr + body

        p = self.data / "trunc47.npz"
        ft = [i / 30.0 for i in range(47)]
        with zipfile.ZipFile(p, "w") as zf:
            zf.writestr("frame_times.npy", _npy_1d(ft, "<f4", "<f"))
            zf.writestr("target_present.npy", _npy_1d([True] * 47, "|b1", "?"))
            zf.writestr("core_offset_start.npy", _npy_1d([1.5], "<f4", "<f"))
            zf.writestr("core_offset_end.npy", _npy_1d([3.5], "<f4", "<f"))
        self.assertEqual(run._npz_core_stats(p, {}), (0, 0.0))

        # N04: next_steps ignores truncated .npz even when pose_index lacks core_span_valid.
        sess_dir = self.data / "sessions" / self.active
        sess_dir.mkdir(parents=True, exist_ok=True)
        run.write(sess_dir / "source.json", {"schema_version": 2})
        cat = {self.active: dict(session_id=self.active, day="2026-12-16", title="N04", sort=1, status="ready")}
        rows = [
            dict(id="t1", session_id=self.active, day="2026-12-16", movement="Squat", decision="accept"),
            dict(id="t2", session_id=self.active, day="2026-12-16", movement="Deadlift", decision="accept"),
        ]
        poses = {
            "t1": {"pose_file": "trunc47.npz", "core_frames": 2, "target_coverage": 1.0},
            "t2": {"pose_file": "trunc47.npz", "core_frames": 2, "target_coverage": 1.0},
        }
        steps = run.next_steps("status", 1, self.data, cat, rows, {}, pose_by_id=poses)
        self.assertFalse(any("train-temporal" in cmd for _, cmd in steps), steps)

        # N04: legacy v2 temporal_predictions.json cache is ignored by pure-stdlib loader.
        (self.data / "models").mkdir(exist_ok=True)
        prev_meta = {
            "feature_version": 2, "classes": ["Deadlift", "Squat"],
            "artifacts": {"pt": "temporal_preview.pt", "onnx": ""},
            "config": {"preprocess_version": 2, "pose_channels": 87, "acc_channels": 5, "min_coverage": 0.2},
        }
        (self.data / "models/temporal_preview.pt").write_bytes(b"pt-stub")
        run.write(self.data / "models/temporal_preview.json", prev_meta)
        fp = run._prediction_cache_fingerprint("preview", prev_meta, self.data, self.data / "models", [dict(id="t1", acc_file="")], {"t1": {"pose_file": "trunc47.npz"}})
        run.write(self.data / "models/temporal_predictions.json", {
            "version": 2, "model_mode": "preview", "model_classes": ["Deadlift", "Squat"],
            "fingerprint": fp, "predictions": {"t1": {"pred": "Squat", "conf": 0.99}},
        })
        with patch.dict("sys.modules", {"temporal": None}):
            self.assertEqual(run._load_temporal_predictions(self.data, [dict(id="t1", acc_file="")], {"t1": {"pose_file": "trunc47.npz"}}), {})

    def test_e12_targeted_upgrade_v2_fails_when_history_api_unavailable_but_replay_succeeds(self):
        s_hist = "WOD-20261210-01M9HBMAM2QNBS3GXPVEM7K6DQ"
        s_rep = "WOD-20261211-01M9HBMAM2QNBS3GXPVEM7K6DR"
        for sid in (s_hist, s_rep):
            sdir = self.data / "sessions" / sid
            sdir.mkdir(parents=True, exist_ok=True)
            run.write(sdir / "source.json", {"schema_version": 1, "session_id": sid})
            run.write(sdir / "rows.json", [])
        cat = {
            s_hist: dict(session_id=s_hist, day="2026-12-10", status="ready", sort=1, count=0, note="", title="H", source="history"),
            s_rep: dict(session_id=s_rep, day="2026-12-11", status="ready", sort=2, count=0, note="", title="R", source="replay"),
        }
        self.api.history = Mock(side_effect=sources.SourceError("offline"))
        args_hist = argparse.Namespace(offline=False, limit=None, retry=False, upgrade_v2=True, profile=1, sessions=[s_hist])
        self.assertTrue(run.sync(self.data, dict(cat), args_hist))

        args_rep = argparse.Namespace(offline=False, limit=None, retry=False, upgrade_v2=True, profile=1, sessions=[s_rep])
        with patch.object(run, "process") as mock_proc:
            self.assertFalse(run.sync(self.data, dict(cat), args_rep))
        mock_proc.assert_called_once()

    def test_e07_train_sh_shebang_and_deferred_counter_next_steps(self):
        sh_path = Path(__file__).resolve().parent / "scripts" / "train.sh"
        content = sh_path.read_text(encoding="utf-8")
        self.assertTrue(content.startswith("#!/bin/bash\n"))
        self.assertIn("연속 카운터 학습 보류", content)
        self.assertEqual(subprocess.run(["bash", "-n", str(sh_path)]).returncode, 0)

        (self.data / "models").mkdir(exist_ok=True)
        run.write(self.data / "models/counter_reviewed.json", {"classes": ["Rest", "Squat"], "artifacts": {"pt": "counter_reviewed.pt", "onnx": ""}})
        steps = run.next_steps("train-counter", 1, self.data, {}, [], {}, train_deferred=True)
        labels = [lbl for lbl, _ in steps]
        self.assertTrue(any("이번 학습 보류됨" in lbl for lbl in labels))
        self.assertFalse(any("--use-onnx" in cmd for _, cmd in steps))


ORIGINAL_REPLAYS = sources.replays
