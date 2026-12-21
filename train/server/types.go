package main

import "encoding/json"

// CatalogItem mirrors entries in train/data/<profile>/catalog.json.
type CatalogItem struct {
	SessionID   string `json:"session_id"`
	Day         string `json:"day"`
	Title       string `json:"title"`
	Sort        float64 `json:"sort"`
	RecordID    int64  `json:"record_id,omitempty"`
	Source      string `json:"source"`
	Status      string `json:"status"`
	Count       int    `json:"count"`
	Note        string `json:"note"`
	NeedsSensor bool   `json:"needs_sensor,omitempty"`
}

// RawRow mirrors entries in sessions/<sid>/rows.json.
type RawRow struct {
	ID                 string   `json:"id"`
	SessionID          string   `json:"session_id"`
	Day                string   `json:"day"`
	Movement           string   `json:"movement"`
	StartSec           float64  `json:"start_sec"`
	EndSec             float64  `json:"end_sec"`
	Seconds            float64  `json:"seconds"`
	Clip               string   `json:"clip"`
	BlackFrames10fps   int      `json:"black_frames_10fps"`
	AccX               *float64 `json:"acc_x"`
	SampleKind         string   `json:"sample_kind,omitempty"`
	ClipStartSec       *float64 `json:"clip_start_sec,omitempty"`
	ClipEndSec         *float64 `json:"clip_end_sec,omitempty"`
	CoreOffsetStart    *float64 `json:"core_offset_start,omitempty"`
	CoreOffsetEnd      *float64 `json:"core_offset_end,omitempty"`
	ConfirmationStatus string   `json:"confirmation_status,omitempty"`
	TrackingBoxes      int      `json:"tracking_boxes,omitempty"`
	RestSource         string   `json:"rest_source,omitempty"`
	AccFile            string   `json:"acc_file,omitempty"`
}

// TrackingAnchor mirrors anchor entries in tracking.json and local clip anchors.
type TrackingAnchor struct {
	T          float64   `json:"t"`
	Box2D      []float64 `json:"box_2d"`
	Confidence float64   `json:"confidence"`
	Nearest    bool      `json:"nearest,omitempty"`
}

// TrackingDoc mirrors sessions/<sid>/tracking.json.
type TrackingDoc struct {
	Version         int              `json:"version"`
	CoordinateSpace string           `json:"coordinate_space"`
	Anchors         []TrackingAnchor `json:"anchors"`
}

// PoseClipMeta mirrors clip entries in pose_index.json.
type PoseClipMeta struct {
	PoseFile       string   `json:"pose_file"`
	QAPreview      string   `json:"qa_preview,omitempty"`
	TargetCoverage *float64 `json:"target_coverage,omitempty"`
}

// PoseIndexDoc mirrors sessions/<sid>/pose_index.json.
type PoseIndexDoc struct {
	Version int                     `json:"version"`
	Clips   map[string]PoseClipMeta `json:"clips"`
	Bouts   map[string]any          `json:"bouts"`
}

// TrainedSessionMeta mirrors per-session provenance in models/reviewed.json.
type TrainedSessionMeta struct {
	Day              string   `json:"day"`
	Count            int      `json:"count"`
	SampleIDs        []string `json:"sample_ids"`
	LabelFingerprint string   `json:"label_fingerprint,omitempty"`
	Models           []string `json:"models,omitempty"`
	HasFingerprint   bool     `json:"-"`
}

// ReviewedModelMeta mirrors models/reviewed.json.
type ReviewedModelMeta struct {
	FeatureVersion    *int                          `json:"feature_version,omitempty"`
	HasFeatureVersion bool                          `json:"-"`
	LabelFingerprint  string                        `json:"label_fingerprint,omitempty"`
	HasFingerprint    bool                          `json:"-"`
	ModelSampleIDs    map[string][]string           `json:"model_sample_ids,omitempty"`
	HasModelSampleIDs bool                          `json:"-"`
	TrainedSampleIDs  []string                      `json:"trained_sample_ids,omitempty"`
	TrainedSessions   map[string]TrainedSessionMeta `json:"trained_sessions,omitempty"`
	HasTrainedSess    bool                          `json:"-"`
}

// TemporalConfig mirrors config inside models/temporal_*.json.
type TemporalConfig struct {
	PreprocessVersion *int     `json:"preprocess_version,omitempty"`
	PoseChannels      *int     `json:"pose_channels,omitempty"`
	AccChannels       *int     `json:"acc_channels,omitempty"`
	MinCoverage       *float64 `json:"min_coverage,omitempty"`
}

// TemporalArtifacts mirrors artifacts inside models/temporal_*.json.
type TemporalArtifacts struct {
	PT   string  `json:"pt,omitempty"`
	ONNX *string `json:"onnx,omitempty"`
}

// TemporalEvalCV mirrors cross_day_group_kfold in temporal evaluation reports.
type TemporalEvalCV struct {
	Evaluated      bool    `json:"evaluated"`
	Accuracy       float64 `json:"accuracy"`
	MacroF1        float64 `json:"macro_f1"`
	ExerciseScored *int    `json:"exercise_scored,omitempty"`
}

// TemporalEvalDoc wraps temporal evaluation reports.
type TemporalEvalDoc struct {
	CrossDayGroupKFold TemporalEvalCV `json:"cross_day_group_kfold"`
}

// TemporalModelMeta mirrors models/temporal_{reviewed,preview}.json.
type TemporalModelMeta struct {
	FeatureVersion   *int               `json:"feature_version,omitempty"`
	LabelFingerprint string             `json:"label_fingerprint,omitempty"`
	Mode             string             `json:"mode"`
	Classes          []string           `json:"classes"`
	TrainedSampleIDs []string           `json:"trained_sample_ids"`
	Evaluation       TemporalEvalDoc    `json:"evaluation"`
	Artifacts        *TemporalArtifacts `json:"artifacts,omitempty"`
	ONNXMaxDiff      json.RawMessage    `json:"onnx_max_diff,omitempty"`
	Config           TemporalConfig     `json:"config"`
}

// CounterEvalCV mirrors cross_day_group_kfold in counter evaluation reports.
type CounterEvalCV struct {
	Evaluated bool    `json:"evaluated"`
	RepMAE    float64 `json:"rep_mae"`
	TimingF1  float64 `json:"timing_f1"`
}

// CounterEvalDoc wraps counter evaluation reports.
type CounterEvalDoc struct {
	CrossDayGroupKFold CounterEvalCV `json:"cross_day_group_kfold"`
}

// CounterModelMeta mirrors models/counter_{reviewed,preview}.json.
type CounterModelMeta struct {
	FeatureVersion *int           `json:"feature_version,omitempty"`
	Mode           string         `json:"mode"`
	Classes        []string       `json:"classes"`
	TrainedBoutIDs []string       `json:"trained_bout_ids"`
	Evaluation     CounterEvalDoc `json:"evaluation"`
}

// CachedPrediction mirrors entries inside models/temporal_predictions.json.
type CachedPrediction struct {
	Pred     string  `json:"pred"`
	Conf     float64 `json:"conf"`
	Top2     string  `json:"top2"`
	Top2Conf float64 `json:"top2_conf"`
	Trained  bool    `json:"trained"`
}

// PredictionCacheDoc mirrors models/temporal_predictions.json.
type PredictionCacheDoc struct {
	Version      int                         `json:"version"`
	ModelMode    string                      `json:"model_mode"`
	Backend      string                      `json:"backend"`
	ModelClasses []string                    `json:"model_classes"`
	Fingerprint  string                      `json:"fingerprint"`
	Predictions  map[string]CachedPrediction `json:"predictions"`
}

// RowView is the normalized clip record sent to the Studio UI.
type RowView struct {
	ID                 string           `json:"id"`
	Movement           string           `json:"movement"`
	OriginalMovement   string           `json:"original_movement"`
	Relabeled          bool             `json:"relabeled"`
	Clip               string           `json:"clip"`
	Decision           string           `json:"decision"`
	BlackFrames10fps   int              `json:"black_frames_10fps"`
	StartSec           float64          `json:"start_sec"`
	EndSec             float64          `json:"end_sec"`
	SampleKind         string           `json:"sample_kind"`
	ClipStartSec       float64          `json:"clip_start_sec"`
	ClipEndSec         float64          `json:"clip_end_sec"`
	CoreOffsetStart    float64          `json:"core_offset_start"`
	CoreOffsetEnd      float64          `json:"core_offset_end"`
	ConfirmationStatus string           `json:"confirmation_status"`
	TrackingBoxes      int              `json:"tracking_boxes"`
	RestSource         string           `json:"rest_source"`
	HasSensor          bool             `json:"has_sensor"`
	Anchors            []TrackingAnchor `json:"anchors"`
	QAPreview          string           `json:"qa_preview"`
	PredMovement       string           `json:"pred_movement"`
	PredConf           *float64         `json:"pred_conf,omitempty"`
	PredTop2           string           `json:"pred_top2"`
	PredTop2Conf       *float64         `json:"pred_top2_conf,omitempty"`
	PredTrained        bool             `json:"pred_trained"`
}

// SessionView is a session plus its normalized rows and training provenance badge.
type SessionView struct {
	CatalogItem
	Rows              []RowView `json:"rows"`
	TrainStatusCode   string    `json:"train_status_code"`
	TrainStatusLabel  string    `json:"train_status_label"`
}

// SessionStatus summarizes one session's training status after an auto-save mutation.
type SessionStatus struct {
	SessionID        string `json:"session_id"`
	TrainStatusCode  string `json:"train_status_code"`
	TrainStatusLabel string `json:"train_status_label"`
}

// CountsSummary aggregates decision totals across all loaded rows.
type CountsSummary struct {
	Total   int `json:"total"`
	Accept  int `json:"accept"`
	Reject  int `json:"reject"`
	Pending int `json:"pending"`
}

// PredMeta summarizes the prediction cache loaded for Active Learning hints.
type PredMeta struct {
	Mode    string   `json:"mode"`
	Backend string   `json:"backend,omitempty"`
	Classes []string `json:"classes"`
}

// BaselineSummary summarizes models/reviewed.json.
type BaselineSummary struct {
	Present  bool   `json:"present"`
	Samples  int    `json:"samples"`
	Sessions int    `json:"sessions"`
	Status   string `json:"status"`
}

// TemporalSummary summarizes models/temporal_reviewed.json.
type TemporalSummary struct {
	Present          bool     `json:"present"`
	Compatible       bool     `json:"compatible"`
	Classes          int      `json:"classes"`
	Samples          int      `json:"samples"`
	Evaluated        bool     `json:"evaluated"`
	EvalNeedsRefresh bool     `json:"eval_needs_refresh,omitempty"`
	Accuracy         *float64 `json:"accuracy,omitempty"`
	MacroF1          *float64 `json:"macro_f1,omitempty"`
}

// CounterSummary summarizes models/counter_reviewed.json.
type CounterSummary struct {
	Present   bool     `json:"present"`
	Mode      string   `json:"mode,omitempty"`
	Classes   int      `json:"classes"`
	Bouts     int      `json:"bouts"`
	Evaluated bool     `json:"evaluated"`
	RepMAE    *float64 `json:"rep_mae,omitempty"`
	TimingF1  *float64 `json:"timing_f1,omitempty"`
}

// ModelSummary bundles baseline, temporal, and counter summaries.
type ModelSummary struct {
	Baseline BaselineSummary `json:"baseline"`
	Temporal TemporalSummary `json:"temporal"`
	Counter  CounterSummary  `json:"counter"`
}

// BootstrapResponse is returned by GET /api/bootstrap.
type BootstrapResponse struct {
	Profile   int           `json:"profile"`
	Sessions  []SessionView `json:"sessions"`
	Movements []string      `json:"movements"`
	PredMeta  PredMeta      `json:"pred_meta"`
	Models    ModelSummary  `json:"models"`
	Counts    CountsSummary `json:"counts"`
	CmdPrefix string        `json:"cmd_prefix"`
}

// PatchDecisionsRequest is the body of PATCH /api/decisions.
type PatchDecisionsRequest struct {
	Decisions map[string]string `json:"decisions"`
}

// PatchDecisionsResponse is returned by PATCH /api/decisions.
type PatchDecisionsResponse struct {
	Saved           int             `json:"saved"`
	Counts          CountsSummary   `json:"counts"`
	SessionStatuses []SessionStatus `json:"session_statuses"`
	BaselineStatus  string          `json:"baseline_status"`
}

// PatchRelabelsRequest is the body of PATCH /api/relabels.
type PatchRelabelsRequest struct {
	Relabels map[string]string `json:"relabels"`
}

// PatchRelabelsResponse is returned by PATCH /api/relabels.
type PatchRelabelsResponse struct {
	Saved           int               `json:"saved"`
	Relabels        map[string]string `json:"relabels"`
	SessionStatuses []SessionStatus   `json:"session_statuses"`
	BaselineStatus  string            `json:"baseline_status"`
}

// ImportDecisionsRequest is the body of POST /api/import.
type ImportDecisionsRequest struct {
	Version          int               `json:"version"`
	Decisions        map[string]string `json:"decisions"`
	Relabels         map[string]string `json:"relabels,omitempty"`
	RelabelsComplete bool              `json:"relabels_complete,omitempty"`
	Replace          bool              `json:"replace,omitempty"`
}

// ImportDecisionsResponse is returned by POST /api/import.
type ImportDecisionsResponse struct {
	Applied         int             `json:"applied"`
	RelabelsApplied int             `json:"relabels_applied"`
	Counts          CountsSummary   `json:"counts"`
	SessionStatuses []SessionStatus `json:"session_statuses"`
	BaselineStatus  string          `json:"baseline_status"`
}

// ExportDecisionsDoc is the downloadable v2 motion-decisions.json format.
type ExportDecisionsDoc struct {
	Version          int               `json:"version"`
	Decisions        map[string]string `json:"decisions"`
	Relabels         map[string]string `json:"relabels"`
	RelabelsComplete bool              `json:"relabels_complete,omitempty"`
}
