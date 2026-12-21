package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func intPtr(v int) *int           { return &v }
func floatPtr(v float64) *float64 { return &v }

func setupTestDataDir(t *testing.T) (string, *Store) {
	t.Helper()
	root := t.TempDir()
	dataDir := filepath.Join(root, "1")
	s1 := "WOD-20261218-01TEST00000000000000000001"
	s2 := "WOD-20261217-01TEST00000000000000000002"
	sSkip := "WARMUP-20261216-01SKIP00000000000000000003"
	sQueue := "WOD-20261215-01QUEUE00000000000000000004"

	mustMkdir := func(rel string) {
		if err := os.MkdirAll(filepath.Join(dataDir, rel), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	mustMkdir("sessions/" + s1 + "/clips")
	mustMkdir("sessions/" + s2 + "/clips")
	mustMkdir("models")

	cat := map[string]CatalogItem{
		s1:     {SessionID: s1, Day: "2026-12-18", Title: "AMRAP 15", Sort: 1790733079.900123, RecordID: 10, Source: "history", Status: "ready", Count: 2, Note: "ok"},
		s2:     {SessionID: s2, Day: "2026-12-17", Title: "Grace", Sort: 1790733079.261584, RecordID: 9, Source: "history", Status: "ready", Count: 2, Note: "second"},
		sSkip:  {SessionID: sSkip, Day: "2026-12-16", Title: "Warmup", Sort: 1790733078.5, RecordID: 8, Source: "history", Status: "skipped", Count: 0, Note: "no reps"},
		sQueue: {SessionID: sQueue, Day: "2026-12-15", Title: "Old", Sort: 1790733077.125, RecordID: 7, Source: "history", Status: "queued", Count: 0, Note: "queued"},
	}
	if err := writeJSONAtomic(filepath.Join(dataDir, "catalog.json"), cat); err != nil {
		t.Fatal(err)
	}

	rows1 := []RawRow{
		{
			ID: "r1", SessionID: s1, Day: "2026-12-18", Movement: "Clean & Jerk",
			StartSec: 1.0, EndSec: 2.5, Seconds: 1.5, Clip: "sessions/" + s1 + "/clips/r1.mp4",
			AccX: floatPtr(0.25), ClipStartSec: floatPtr(0.5), ClipEndSec: floatPtr(3.0),
			CoreOffsetStart: floatPtr(0.5), CoreOffsetEnd: floatPtr(2.0),
			ConfirmationStatus: "confirmed_exact", TrackingBoxes: 2,
		},
		{
			ID: "r2", SessionID: s1, Day: "2026-12-18", Movement: "Rest",
			StartSec: 4.0, EndSec: 6.0, Seconds: 2.0, Clip: "sessions/" + s1 + "/clips/r2.mp4",
			AccX: nil, SampleKind: "rest", RestSource: "observed_rest",
		},
	}
	rows2 := []RawRow{
		{
			ID: "r3", SessionID: s2, Day: "2026-12-17", Movement: "Squat",
			StartSec: 10.0, EndSec: 12.0, Seconds: 2.0, Clip: "sessions/" + s2 + "/clips/r3.mp4",
			AccX: floatPtr(0.1), TrackingBoxes: 1,
		},
		{
			ID: "r4", SessionID: s2, Day: "2026-12-17", Movement: "Deadlift",
			StartSec: 20.0, EndSec: 22.0, Seconds: 2.0, Clip: "sessions/" + s2 + "/clips/r4.mp4",
			AccX: nil, TrackingBoxes: 0,
		},
	}
	if err := writeJSONAtomic(filepath.Join(dataDir, "sessions", s1, "rows.json"), rows1); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONAtomic(filepath.Join(dataDir, "sessions", s2, "rows.json"), rows2); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONAtomic(filepath.Join(dataDir, "sessions", s1, "tracking.json"), TrackingDoc{
		Version:         1,
		CoordinateSpace: "ymin_xmin_ymax_xmax_0_1000",
		Anchors: []TrackingAnchor{
			{T: 1.5, Box2D: []float64{100, 200, 800, 600}, Confidence: 0.95},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONAtomic(filepath.Join(dataDir, "sessions", s2, "tracking.json"), TrackingDoc{
		Version:         1,
		CoordinateSpace: "ymin_xmin_ymax_xmax_0_1000",
		Anchors: []TrackingAnchor{
			{T: 26.0, Box2D: []float64{120, 220, 820, 620}, Confidence: 0.85},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONAtomic(filepath.Join(dataDir, "sessions", s1, "pose_index.json"), PoseIndexDoc{
		Version: 1,
		Clips:   map[string]PoseClipMeta{"r1": {PoseFile: "sessions/" + s1 + "/poses/r1.npz", QAPreview: "qa_previews/r1.mp4"}},
	}); err != nil {
		t.Fatal(err)
	}

	if err := writeJSONAtomic(filepath.Join(dataDir, "decisions.json"), map[string]string{
		"r1": "accept",
		"r2": "pending",
		"r3": "accept",
		"r4": "pending",
	}); err != nil {
		t.Fatal(err)
	}

	// Write reviewed.json matching r1 & r3 exactly with v1 fingerprints.
	fp1 := labelFingerprint([][2]string{{"r1", "Clean & Jerk"}}, 1)
	fp2 := labelFingerprint([][2]string{{"r3", "Squat"}}, 1)
	overallFP := labelFingerprint([][2]string{{"r1", "Clean & Jerk"}, {"r3", "Squat"}}, 1)
	reviewed := map[string]any{
		"feature_version":    1,
		"label_fingerprint":  overallFP,
		"model_sample_ids":   map[string][]string{"sensor": {"r1", "r3"}, "video": {"r1", "r3"}},
		"trained_sample_ids": []string{"r1", "r3"},
		"trained_sessions": map[string]any{
			s1: map[string]any{"day": "2026-12-18", "count": 1, "sample_ids": []string{"r1"}, "label_fingerprint": fp1, "models": []string{"sensor", "video"}},
			s2: map[string]any{"day": "2026-12-17", "count": 1, "sample_ids": []string{"r3"}, "label_fingerprint": fp2, "models": []string{"sensor", "video"}},
		},
	}
	if err := writeJSONAtomic(filepath.Join(dataDir, "models", "reviewed.json"), reviewed); err != nil {
		t.Fatal(err)
	}

	// Stub media files.
	if err := os.WriteFile(filepath.Join(dataDir, "sessions", s1, "clips", "r1.mp4"), bytes.Repeat([]byte("A"), 256), 0o600); err != nil {
		t.Fatal(err)
	}
	return dataDir, NewStore(1, dataDir, root)
}

func TestLabelFingerprintMatchesPythonParity(t *testing.T) {
	pairs := [][2]string{
		{"b", "Clean & Jerk"},
		{"a", "오버헤드 스쿼트"},
		{"c", "  Wallball Shot "},
	}
	got := labelFingerprint(pairs, 1)

	pyCmd := exec.Command("python3", "-c", `
import hashlib, json
pairs = sorted((str(r), str(m).strip()) for r, m in [("b", "Clean & Jerk"), ("a", "오버헤드 스쿼트"), ("c", "  Wallball Shot ")])
raw = json.dumps({"feature_version": 1, "pairs": pairs}, sort_keys=True, ensure_ascii=False, separators=(",", ":")).encode("utf-8")
print(hashlib.sha256(raw).hexdigest())
`)
	out, err := pyCmd.Output()
	if err != nil {
		t.Fatalf("python3 parity check failed: %v", err)
	}
	want := strings.TrimSpace(string(out))
	if got != want {
		t.Fatalf("labelFingerprint mismatch:\n got=%s\nwant=%s", got, want)
	}
}

func TestSessionTrainStatusParity(t *testing.T) {
	s1 := "S1"
	fpOK := labelFingerprint([][2]string{{"a", "Clean & Jerk"}}, 1)
	meta := &ReviewedModelMeta{
		FeatureVersion:    intPtr(1),
		HasFeatureVersion: true,
		LabelFingerprint:  fpOK,
		HasFingerprint:    true,
		HasModelSampleIDs: true,
		ModelSampleIDs:    map[string][]string{"video": {"a"}},
		TrainedSampleIDs:  []string{"a"},
		HasTrainedSess:    true,
		TrainedSessions: map[string]TrainedSessionMeta{
			s1: {Day: "2026-12-18", Count: 1, SampleIDs: []string{"a"}, LabelFingerprint: fpOK, HasFingerprint: true, Models: []string{"video"}},
		},
	}
	ready := CatalogItem{SessionID: s1, Status: "ready"}

	cases := []struct {
		name     string
		item     CatalogItem
		rows     []RowView
		art      *ReviewedModelMeta
		expMod   []string
		wantCode string
		wantLbl  string
	}{
		{"skipped", CatalogItem{Status: "skipped"}, nil, meta, nil, "skipped", "반복없음"},
		{"unsynced", CatalogItem{Status: "queued"}, nil, meta, nil, "unsynced", "미수집"},
		{"needs_review", ready, []RowView{{ID: "x", Movement: "Squat", Decision: "pending"}}, meta, nil, "needs_review", "검수대기(대기 1)"},
		{"no_accepted", ready, []RowView{{ID: "x", Movement: "Rest", Decision: "accept"}}, meta, nil, "no_accepted", "채택없음"},
		{"needs_retrain_legacy", ready, []RowView{{ID: "a", Movement: "Clean & Jerk", Decision: "accept"}}, &ReviewedModelMeta{}, nil, "needs_retrain", "재학습필요(이력미기록)"},
		{"needs_retrain_unknown_fp", ready, []RowView{{ID: "a", Movement: "Clean & Jerk", Decision: "accept"}}, &ReviewedModelMeta{HasTrainedSess: true}, nil, "needs_retrain", "재학습필요(이력미확인)"},
		{"untrained_no_model", ready, []RowView{{ID: "a", Movement: "Clean & Jerk", Decision: "accept"}}, nil, nil, "untrained", "미학습(재학습필요)"},
		{"trained", ready, []RowView{{ID: "a", Movement: "Clean & Jerk", Decision: "accept"}}, meta, []string{"video"}, "trained", "학습완료"},
		{"stale_input_sensor_restored", ready, []RowView{{ID: "a", Movement: "Clean & Jerk", Decision: "accept", HasSensor: true}}, meta, []string{"sensor", "video"}, "stale", "입력변경(재학습필요)"},
		{"partial_trained", ready, []RowView{{ID: "a", Movement: "Clean & Jerk", Decision: "accept"}, {ID: "b", Movement: "Squat", Decision: "pending"}}, meta, []string{"video"}, "partial_trained", "일부학습(대기 1)"},
		{"stale_relabel", ready, []RowView{{ID: "a", Movement: "Power Clean", Decision: "accept"}}, meta, []string{"video"}, "stale", "판정변경(재학습필요)"},
		{"untrained_other_session", CatalogItem{SessionID: "S2", Status: "ready"}, []RowView{{ID: "z", Movement: "Squat", Decision: "accept"}}, meta, nil, "untrained", "미학습(재학습필요)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, lbl := sessionTrainStatus(tc.item, tc.rows, tc.art, tc.expMod)
			if code != tc.wantCode || lbl != tc.wantLbl {
				t.Fatalf("got (%q, %q), want (%q, %q)", code, lbl, tc.wantCode, tc.wantLbl)
			}
		})
	}
}

func TestStoreBootstrapAndPredictionCompatibility(t *testing.T) {
	dataDir, store := setupTestDataDir(t)

	// Legacy v1 temporal model + prediction cache must be ignored.
	if err := writeJSONAtomic(filepath.Join(dataDir, "models", "temporal_preview.json"), map[string]any{
		"classes": []string{"Clean & Jerk", "Squat"},
		"config":  map[string]any{"pose_channels": 88, "acc_channels": 5},
	}); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONAtomic(filepath.Join(dataDir, "models", "temporal_predictions.json"), map[string]any{
		"version":       2,
		"model_mode":    "preview",
		"backend":       "onnx",
		"model_classes": []string{"Clean & Jerk", "Squat"},
		"predictions":   map[string]any{"r1": map[string]any{"pred": "Squat", "conf": 0.9}},
	}); err != nil {
		t.Fatal(err)
	}

	boot, err := store.LoadBootstrap()
	if err != nil {
		t.Fatalf("LoadBootstrap failed: %v", err)
	}
	if len(boot.Sessions) != 4 || boot.Sessions[0].Day != "2026-12-18" {
		t.Fatalf("unexpected session ordering: %+v", boot.Sessions)
	}
	if boot.Counts != (CountsSummary{Total: 4, Accept: 2, Reject: 0, Pending: 2}) {
		t.Fatalf("unexpected counts: %+v", boot.Counts)
	}
	if boot.PredMeta.Mode != "" || boot.Sessions[0].Rows[0].PredMovement != "" {
		t.Fatalf("expected incompatible v1 prediction cache to be ignored: %+v", boot.PredMeta)
	}
	r1 := boot.Sessions[0].Rows[0]
	if !r1.HasSensor || len(r1.Anchors) != 1 || r1.Anchors[0].Nearest || r1.Anchors[0].T != 1.0 {
		t.Fatalf("unexpected r1 fields/anchors: %+v", r1)
	}
	r4 := boot.Sessions[1].Rows[1]
	if len(r4.Anchors) != 1 || !r4.Anchors[0].Nearest {
		t.Fatalf("expected nearest anchor fallback for r4: %+v", r4.Anchors)
	}

	// Compatible v2 temporal metadata + artifact + pose file + exact Python-parity prediction cache must be loaded.
	s1 := "WOD-20261218-01TEST00000000000000000001"
	poseRel := "sessions/" + s1 + "/poses/r1.npz"
	poseFull := filepath.Join(dataDir, filepath.FromSlash(poseRel))
	if err := os.MkdirAll(filepath.Dir(poseFull), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(poseFull, []byte("npz-stub"), 0o600); err != nil {
		t.Fatal(err)
	}
	onnxFull := filepath.Join(dataDir, "models", "temporal_reviewed.onnx")
	if err := os.WriteFile(onnxFull, []byte("onnx-stub"), 0o600); err != nil {
		t.Fatal(err)
	}
	onnxName := "temporal_reviewed.onnx"
	minCov := 0.2
	pv := 2
	pc := 87
	ac := 5
	tMetaObj := map[string]any{
		"feature_version":    2,
		"label_fingerprint":  "abc123",
		"classes":            []string{"Clean & Jerk", "Squat"},
		"trained_sample_ids": []string{"r3", "r1"},
		"artifacts":          map[string]any{"pt": "temporal_reviewed.pt", "onnx": onnxName},
		"onnx_max_diff":      json.RawMessage("1.4e-06"),
		"config":             map[string]any{"preprocess_version": 2, "pose_channels": 87, "acc_channels": 5, "min_coverage": minCov},
	}
	if err := writeJSONAtomic(filepath.Join(dataDir, "models", "temporal_reviewed.json"), tMetaObj); err != nil {
		t.Fatal(err)
	}
	rawRows := []RawRow{{ID: "r1", AccFile: ""}}
	poseMap := map[string]PoseClipMeta{"r1": {PoseFile: poseRel}}
	tMetaStruct := &TemporalModelMeta{
		FeatureVersion:   &pv,
		LabelFingerprint: "abc123",
		Classes:          []string{"Clean & Jerk", "Squat"},
		TrainedSampleIDs: []string{"r3", "r1"},
		Artifacts:        &TemporalArtifacts{PT: "temporal_reviewed.pt", ONNX: &onnxName},
		ONNXMaxDiff:      json.RawMessage("1.4e-06"),
		Config:           TemporalConfig{PreprocessVersion: &pv, PoseChannels: &pc, AccChannels: &ac, MinCoverage: &minCov},
	}
	gotFP, ok := predictionCacheFingerprint("reviewed", tMetaStruct, dataDir, filepath.Join(dataDir, "models"), rawRows, poseMap)
	if !ok {
		t.Fatal("expected predictionCacheFingerprint to succeed")
	}

	// Verify byte-for-byte SHA-256 parity with train/run.py _prediction_cache_fingerprint.
	pyCmd := exec.Command("python3", "-c", `
import json, sys
from pathlib import Path
sys.path.insert(0, "..")
import run
data = Path(sys.argv[1])
meta = json.loads((data / "models/temporal_reviewed.json").read_text())
rows = [{"id": "r1", "acc_file": ""}]
pose_idx = {"r1": {"pose_file": sys.argv[2]}}
print(run._prediction_cache_fingerprint("reviewed", meta, data, data / "models", rows, pose_idx))
`, dataDir, poseRel)
	pyOut, err := pyCmd.Output()
	if err != nil {
		t.Fatalf("python parity check failed: %v", err)
	}
	if wantFP := strings.TrimSpace(string(pyOut)); gotFP != wantFP {
		t.Fatalf("predictionCacheFingerprint mismatch:\n got=%s\nwant=%s", gotFP, wantFP)
	}

	if err := writeJSONAtomic(filepath.Join(dataDir, "models", "temporal_predictions.json"), map[string]any{
		"version":       3,
		"model_mode":    "reviewed",
		"backend":       "onnx",
		"model_classes": []string{"Clean & Jerk", "Squat"},
		"fingerprint":   gotFP,
		"predictions":   map[string]any{"r1": map[string]any{"pred": "Clean & Jerk", "conf": 0.94, "top2": "Squat", "top2_conf": 0.06, "trained": true}},
	}); err != nil {
		t.Fatal(err)
	}
	boot2, err := store.LoadBootstrap()
	if err != nil {
		t.Fatalf("LoadBootstrap v3 failed: %v", err)
	}
	if boot2.PredMeta.Mode != "reviewed" || boot2.Sessions[0].Rows[0].PredMovement != "Clean & Jerk" {
		t.Fatalf("expected compatible v3 predictions to load: %+v / %+v", boot2.PredMeta, boot2.Sessions[0].Rows[0])
	}
	if !boot2.Models.Temporal.Compatible {
		t.Fatalf("expected Temporal.Compatible=true")
	}

	// N04: legacy v2 prediction cache -> ignored.
	if err := writeJSONAtomic(filepath.Join(dataDir, "models", "temporal_predictions.json"), map[string]any{
		"version":       2,
		"model_mode":    "reviewed",
		"backend":       "onnx",
		"model_classes": []string{"Clean & Jerk", "Squat"},
		"fingerprint":   gotFP,
		"predictions":   map[string]any{"r1": map[string]any{"pred": "Deadlift", "conf": 0.99}},
	}); err != nil {
		t.Fatal(err)
	}
	bootLegacyV2, err := store.LoadBootstrap()
	if err != nil {
		t.Fatalf("LoadBootstrap legacy v2 failed: %v", err)
	}
	if bootLegacyV2.PredMeta.Mode != "" || bootLegacyV2.Sessions[0].Rows[0].PredMovement != "" {
		t.Fatalf("expected legacy v2 prediction cache to be ignored: %+v", bootLegacyV2.PredMeta)
	}

	// D05: stale fingerprint -> ignored.
	if err := writeJSONAtomic(filepath.Join(dataDir, "models", "temporal_predictions.json"), map[string]any{
		"version":       3,
		"model_mode":    "reviewed",
		"backend":       "onnx",
		"model_classes": []string{"Clean & Jerk", "Squat"},
		"fingerprint":   "wrong-fp",
		"predictions":   map[string]any{"r1": map[string]any{"pred": "Deadlift", "conf": 0.99}},
	}); err != nil {
		t.Fatal(err)
	}
	bootBadFP, err := store.LoadBootstrap()
	if err != nil {
		t.Fatalf("LoadBootstrap bad fp failed: %v", err)
	}
	if bootBadFP.PredMeta.Mode != "" || bootBadFP.Sessions[0].Rows[0].PredMovement != "" {
		t.Fatalf("expected stale fingerprint cache to be ignored: %+v", bootBadFP.PredMeta)
	}

	// D05: valid fingerprint but modified .npz input file -> ignored.
	if err := writeJSONAtomic(filepath.Join(dataDir, "models", "temporal_predictions.json"), map[string]any{
		"version":       3,
		"model_mode":    "reviewed",
		"backend":       "onnx",
		"model_classes": []string{"Clean & Jerk", "Squat"},
		"fingerprint":   gotFP,
		"predictions":   map[string]any{"r1": map[string]any{"pred": "Clean & Jerk", "conf": 0.94}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(poseFull, []byte("npz-stub-modified"), 0o600); err != nil {
		t.Fatal(err)
	}
	bootModNPZ, err := store.LoadBootstrap()
	if err != nil {
		t.Fatalf("LoadBootstrap mod npz failed: %v", err)
	}
	if bootModNPZ.PredMeta.Mode != "" || bootModNPZ.Sessions[0].Rows[0].PredMovement != "" {
		t.Fatalf("expected cache after .npz mutation to be ignored: %+v", bootModNPZ.PredMeta)
	}

	// D05: deleted model weight artifact -> ignored.
	if err := os.Remove(onnxFull); err != nil {
		t.Fatal(err)
	}
	bootNoWeight, err := store.LoadBootstrap()
	if err != nil {
		t.Fatalf("LoadBootstrap no weight failed: %v", err)
	}
	if bootNoWeight.PredMeta.Mode != "" || bootNoWeight.Sessions[0].Rows[0].PredMovement != "" {
		t.Fatalf("expected cache with missing weights to be ignored: %+v", bootNoWeight.PredMeta)
	}
}

func TestStorePatchImportExportPermissionsAndLock(t *testing.T) {
	dataDir, store := setupTestDataDir(t)

	res, err := store.PatchDecisions(map[string]string{"r2": "reject"})
	if err != nil {
		t.Fatalf("PatchDecisions failed: %v", err)
	}
	if res.Saved != 1 || res.Counts.Reject != 1 || res.Counts.Pending != 1 {
		t.Fatalf("unexpected patch response: %+v", res)
	}
	info, err := os.Stat(filepath.Join(dataDir, "decisions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected decisions.json mode 0600, got %o", info.Mode().Perm())
	}

	// Relabel r1 -> marks session stale; resetting to original deletes key.
	relRes, err := store.PatchRelabels(map[string]string{"r1": "Power Clean"})
	if err != nil {
		t.Fatalf("PatchRelabels failed: %v", err)
	}
	if relRes.Relabels["r1"] != "Power Clean" || relRes.BaselineStatus != "재학습필요" {
		t.Fatalf("unexpected relabel response: %+v", relRes)
	}
	if relRes.SessionStatuses[0].TrainStatusCode != "stale" {
		t.Fatalf("expected session 0 stale after relabel, got %+v", relRes.SessionStatuses[0])
	}
	resetRes, err := store.PatchRelabels(map[string]string{"r1": "Clean & Jerk"})
	if err != nil {
		t.Fatalf("PatchRelabels reset failed: %v", err)
	}
	if _, exists := resetRes.Relabels["r1"]; exists {
		t.Fatalf("expected original movement relabel to delete key, got %+v", resetRes.Relabels)
	}
	if resetRes.BaselineStatus != "최신" {
		t.Fatalf("expected baseline back to 최신, got %s", resetRes.BaselineStatus)
	}

	// Import conflict without Replace -> ConflictError.
	_, err = store.ImportDecisions(ImportDecisionsRequest{
		Version:   2,
		Decisions: map[string]string{"r1": "reject"},
	})
	var conflict *ConflictError
	if !errors.As(err, &conflict) || conflict.Conflicts != 1 {
		t.Fatalf("expected ConflictError(1), got %v", err)
	}
	// Import with Replace succeeds.
	impRes, err := store.ImportDecisions(ImportDecisionsRequest{
		Version:   2,
		Decisions: map[string]string{"r1": "reject"},
		Replace:   true,
	})
	if err != nil || impRes.Applied != 1 {
		t.Fatalf("ImportDecisions replace failed: res=%+v err=%v", impRes, err)
	}

	// Export returns version 2 with all ready sample IDs.
	expBytes, err := store.ExportDecisions()
	if err != nil {
		t.Fatalf("ExportDecisions failed: %v", err)
	}
	var exp ExportDecisionsDoc
	if err := json.Unmarshal(expBytes, &exp); err != nil {
		t.Fatal(err)
	}
	if exp.Version != 2 || len(exp.Decisions) != 4 || exp.Decisions["r1"] != "reject" {
		t.Fatalf("unexpected export doc: %+v", exp)
	}

	// External flock on pipeline .lock must NOT block Studio reads/writes/exports.
	pipelineLock, err := os.OpenFile(filepath.Join(dataDir, ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer pipelineLock.Close()
	if err := syscall.Flock(int(pipelineLock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Flock(int(pipelineLock.Fd()), syscall.LOCK_UN) }()

	if _, err := store.LoadBootstrap(); err != nil {
		t.Fatalf("LoadBootstrap should succeed while .lock is held: %v", err)
	}
	if _, err := store.PatchDecisions(map[string]string{"r4": "accept"}); err != nil {
		t.Fatalf("PatchDecisions should succeed while .lock is held: %v", err)
	}
	if _, err := store.ExportDecisions(); err != nil {
		t.Fatalf("ExportDecisions should succeed while .lock is held: %v", err)
	}

	// External flock on .decisions.lock yields ErrLocked.
	decLock, err := os.OpenFile(filepath.Join(dataDir, ".decisions.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer decLock.Close()
	if err := syscall.Flock(int(decLock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Flock(int(decLock.Fd()), syscall.LOCK_UN) }()

	_, err = store.PatchDecisions(map[string]string{"r4": "pending"})
	if !errors.Is(err, ErrLocked) {
		t.Fatalf("expected ErrLocked when .decisions.lock is held, got %v", err)
	}
}

func TestStoreD07ValidationBeforeWriteAndImportRollback(t *testing.T) {
	dataDir, store := setupTestDataDir(t)
	decPath := filepath.Join(dataDir, "decisions.json")
	relPath := filepath.Join(dataDir, "relabels.json")
	reviewedPath := filepath.Join(dataDir, "models", "reviewed.json")

	origDec, err := os.ReadFile(decPath)
	if err != nil {
		t.Fatal(err)
	}
	origReviewed, err := os.ReadFile(reviewedPath)
	if err != nil {
		t.Fatal(err)
	}

	// Corrupt reviewed.json -> PatchDecisions, PatchRelabels, ImportDecisions fail WITHOUT mutating disk.
	if err := os.WriteFile(reviewedPath, []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PatchDecisions(map[string]string{"r2": "reject"}); err == nil {
		t.Fatal("expected PatchDecisions to fail when reviewed.json is corrupt")
	}
	if _, err := store.PatchRelabels(map[string]string{"r1": "Power Clean"}); err == nil {
		t.Fatal("expected PatchRelabels to fail when reviewed.json is corrupt")
	}
	if _, err := store.ImportDecisions(ImportDecisionsRequest{
		Version:   2,
		Decisions: map[string]string{"r2": "accept"},
		Relabels:  map[string]string{"r1": "Power Clean"},
	}); err == nil {
		t.Fatal("expected ImportDecisions to fail when reviewed.json is corrupt")
	}
	afterDec, err := os.ReadFile(decPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(afterDec, origDec) {
		t.Fatalf("decisions.json mutated on failed validation:\n got=%s\nwant=%s", afterDec, origDec)
	}
	if _, err := os.Stat(relPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("relabels.json should not be created on failed validation, err=%v", err)
	}

	// Restore valid reviewed.json and simulate failure on second write (relabels.json) during ImportDecisions.
	if err := os.WriteFile(reviewedPath, origReviewed, 0o600); err != nil {
		t.Fatal(err)
	}
	store.writeJSONFn = func(path string, payload any) error {
		if filepath.Base(path) == "relabels.json" {
			return errors.New("injected disk full on relabels.json")
		}
		return writeJSONAtomic(path, payload)
	}
	_, err = store.ImportDecisions(ImportDecisionsRequest{
		Version:   2,
		Decisions: map[string]string{"r2": "reject"},
		Relabels:  map[string]string{"r1": "Power Clean"},
	})
	if err == nil || !strings.Contains(err.Error(), "injected disk full") {
		t.Fatalf("expected injected relabels write failure, got %v", err)
	}
	rolledBackDec, err := os.ReadFile(decPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(rolledBackDec, origDec) {
		t.Fatalf("decisions.json was not rolled back after relabels write failure:\n got=%s\nwant=%s", rolledBackDec, origDec)
	}
}

func TestStoreE02CanonicalRestE04RelabelsCompleteAndD04EvalRefresh(t *testing.T) {
	dataDir, store := setupTestDataDir(t)

	// E02: "휴식" and "rest" canonicalize to "Rest", preserving OriginalMovement for reset.
	if _, err := store.PatchRelabels(map[string]string{"r1": "휴식", "r2": "rest"}); err != nil {
		t.Fatalf("PatchRelabels failed: %v", err)
	}
	boot, err := store.LoadBootstrap()
	if err != nil {
		t.Fatal(err)
	}
	row1 := boot.Sessions[0].Rows[0]
	row2 := boot.Sessions[0].Rows[1]
	if row1.Movement != "Rest" || row1.OriginalMovement != "Clean & Jerk" || row1.SampleKind != "rest" {
		t.Fatalf("expected r1 canonical Rest preserving original, got %+v", row1)
	}
	if row2.Movement != "Rest" {
		t.Fatalf("expected r2 canonical Rest, got %+v", row2)
	}
	// Resetting r1/r2 restores originals.
	if _, err := store.PatchRelabels(map[string]string{"r1": "", "r2": ""}); err != nil {
		t.Fatal(err)
	}

	// E04: ExportDecisions sets relabels_complete=true; full restore with Replace clears later relabels.
	backupBytes, err := store.ExportDecisions()
	if err != nil {
		t.Fatal(err)
	}
	var backup ExportDecisionsDoc
	if err := json.Unmarshal(backupBytes, &backup); err != nil {
		t.Fatal(err)
	}
	if !backup.RelabelsComplete {
		t.Fatalf("expected ExportDecisions to set relabels_complete=true")
	}
	if _, err := store.PatchDecisions(map[string]string{"r1": "reject"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PatchRelabels(map[string]string{"r1": "Deadlift"}); err != nil {
		t.Fatal(err)
	}
	var conflict *ConflictError
	_, err = store.ImportDecisions(ImportDecisionsRequest{
		Version:          backup.Version,
		Decisions:        backup.Decisions,
		Relabels:         backup.Relabels,
		RelabelsComplete: backup.RelabelsComplete,
		Replace:          false,
	})
	if !errors.As(err, &conflict) || conflict.Conflicts < 2 {
		t.Fatalf("expected conflict on decision + omitted relabel, got %v", err)
	}
	reimpResp, err := store.ImportDecisions(ImportDecisionsRequest{
		Version:          backup.Version,
		Decisions:        backup.Decisions,
		Relabels:         backup.Relabels,
		RelabelsComplete: backup.RelabelsComplete,
		Replace:          true,
	})
	if err != nil {
		t.Fatalf("full backup restore failed: %v", err)
	}
	// E04: only the 1 actually cleared relabel counts as RelabelsApplied.
	if reimpResp.RelabelsApplied != 1 {
		t.Fatalf("expected RelabelsApplied=1 when clearing 1 relabel, got %d", reimpResp.RelabelsApplied)
	}
	// Re-importing the exact same backup reports RelabelsApplied=0.
	noopResp, err := store.ImportDecisions(ImportDecisionsRequest{
		Version:          backup.Version,
		Decisions:        backup.Decisions,
		Relabels:         backup.Relabels,
		RelabelsComplete: backup.RelabelsComplete,
		Replace:          true,
	})
	if err != nil {
		t.Fatalf("noop full backup restore failed: %v", err)
	}
	if noopResp.RelabelsApplied != 0 {
		t.Fatalf("expected RelabelsApplied=0 on unchanged full backup, got %d", noopResp.RelabelsApplied)
	}
	bootRestored, err := store.LoadBootstrap()
	if err != nil {
		t.Fatal(err)
	}
	if bootRestored.Sessions[0].Rows[0].Decision != "accept" || bootRestored.Sessions[0].Rows[0].Movement != "Clean & Jerk" || bootRestored.Sessions[0].Rows[0].Relabeled {
		t.Fatalf("expected r1 restored to Clean & Jerk / accept, got %+v", bootRestored.Sessions[0].Rows[0])
	}

	// Partial import without relabels_complete leaves untouched relabels intact.
	if _, err := store.PatchRelabels(map[string]string{"r1": "Power Clean"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ImportDecisions(ImportDecisionsRequest{
		Version:   2,
		Decisions: map[string]string{"r1": "accept"},
		Relabels:  map[string]string{},
		Replace:   true,
	}); err != nil {
		t.Fatal(err)
	}
	bootMerged, err := store.LoadBootstrap()
	if err != nil {
		t.Fatal(err)
	}
	if bootMerged.Sessions[0].Rows[0].Movement != "Power Clean" {
		t.Fatalf("expected partial merge import to preserve r1 relabel, got %+v", bootMerged.Sessions[0].Rows[0])
	}

	// D04-b: legacy temporal_reviewed.json with evaluated=true and missing/0 exercise_scored -> EvalNeedsRefresh=true.
	pv, pc, ac := 2, 87, 5
	tPath := filepath.Join(dataDir, "models", "temporal_reviewed.json")
	writeMeta := func(cv map[string]any) {
		if err := writeJSONAtomic(tPath, map[string]any{
			"feature_version": pv,
			"mode":            "reviewed",
			"classes":         []string{"Rest", "Squat"},
			"evaluation":      map[string]any{"cross_day_group_kfold": cv},
			"config":          map[string]any{"preprocess_version": pv, "pose_channels": pc, "acc_channels": ac},
		}); err != nil {
			t.Fatal(err)
		}
	}
	writeMeta(map[string]any{"evaluated": true, "accuracy": 1.0, "macro_f1": 1.0})
	bLegacy, err := store.LoadBootstrap()
	if err != nil {
		t.Fatal(err)
	}
	if bLegacy.Models.Temporal.Evaluated || !bLegacy.Models.Temporal.EvalNeedsRefresh {
		t.Fatalf("expected missing exercise_scored to flag EvalNeedsRefresh, got %+v", bLegacy.Models.Temporal)
	}
	writeMeta(map[string]any{"evaluated": true, "accuracy": 0.9, "macro_f1": 0.85, "exercise_scored": 0})
	bZero, err := store.LoadBootstrap()
	if err != nil {
		t.Fatal(err)
	}
	if bZero.Models.Temporal.Evaluated || !bZero.Models.Temporal.EvalNeedsRefresh {
		t.Fatalf("expected exercise_scored=0 to flag EvalNeedsRefresh, got %+v", bZero.Models.Temporal)
	}
	writeMeta(map[string]any{"evaluated": true, "accuracy": 0.9, "macro_f1": 0.85, "exercise_scored": 12})
	bValid, err := store.LoadBootstrap()
	if err != nil {
		t.Fatal(err)
	}
	if !bValid.Models.Temporal.Evaluated || bValid.Models.Temporal.EvalNeedsRefresh {
		t.Fatalf("expected exercise_scored=12 to be valid, got %+v", bValid.Models.Temporal)
	}
}
