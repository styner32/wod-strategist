package db

import "time"

const (
	RecordingMediaVersion    = 1
	MergeBackendRedis        = "redis"
	MergeBackendCloudRunJobs = "cloud_run_jobs"
)

// RecordingMediaManifestEntry identifies immutable, server-admitted source bytes.
// HTTP receipts encode these integers as strings to preserve JavaScript precision.
type RecordingMediaManifestEntry struct {
	ChunkID          uint  `json:"chunk_id"`
	SourceGeneration int64 `json:"source_generation"`
}

type RecordingMediaRun struct {
	ID                            uint `gorm:"primaryKey"`
	ProfileID                     uint
	SessionID                     string
	Version                       int
	State                         string
	Manifest                      JSONDocument
	ManifestHash                  string
	Payload                       JSONDocument
	OutputProfile                 JSONDocument
	Intervals                     JSONDocument
	MergeBackend                  string
	MergeExecutionBackend         string
	VideoAnalysisExecutionBackend string
	VideoAnalysisCheckAt          *time.Time
	Pass2PollExecutionBackend     string
	Pass2PollCheckAt              *time.Time
	Pass2SegmentExecutionBackend  string
	FinalizeExecutionBackend      string
	FinalizeCheckAt               *time.Time
	CoordinateUseCloudTasks       bool
	CoordinateExecutionBackend    string
	CoordinateSeq                 int64
	CoordinateDirty               bool
	CoordinateLeaseToken          string
	CoordinateCheckAt             *time.Time
	MergeJobSlot                  int
	MergedObject                  string
	MergedGeneration              int64
	MergedBytes                   int64
	MergedStagingObject           string
	MergedStagingGeneration       int64
	FailedStage                   string
	Attempts                      int
	AnalysisAttempts              int
	DispatchVersion               int64
	NextAttemptAt                 *time.Time
	LeaseToken                    string
	LeaseExpiresAt                *time.Time
	SafeError                     string
	ActivityDispatched            bool
	AnalysisDispatched            bool
	CreatedAt                     time.Time
	UpdatedAt                     time.Time
}

type RecordingChunk struct {
	ID                 uint `gorm:"primaryKey"`
	RunID              uint
	ProfileID          uint
	SessionID          string
	ClientChunkID      string
	CaptureOrder       int
	SourceURI          string
	SourceObject       string
	SourceGeneration   int64
	SourceBytes        int64
	CaptureStartSecs   float64
	CaptureEndSecs     float64
	SourceProfile      JSONDocument
	SourceTimeline     JSONDocument
	LeadingTrimSecs    float64
	ProbeReady         bool
	AIType             string       `gorm:"column:ai_type"`
	AIPayload          JSONDocument `gorm:"column:ai_payload"`
	AIDispatched       bool         `gorm:"column:ai_dispatched"`
	AIUseCloudTasks    bool         `gorm:"column:ai_use_cloud_tasks"`
	AIExecutionBackend string       `gorm:"column:ai_execution_backend"`
	AIDispatchVersion  int64        `gorm:"column:ai_dispatch_version"`
	AIAttempts         int          `gorm:"column:ai_attempts"`
	AINextAttemptAt    *time.Time   `gorm:"column:ai_next_attempt_at"`
	AICheckAt          *time.Time   `gorm:"column:ai_check_at"`
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

// A completed observation wins over older failures for the same receipt.
const missingCompletedChunkSQL = `NOT EXISTS (
		SELECT 1 FROM chunk_analysis_results a
		WHERE a.profile_id = c.profile_id AND a.session_id = c.session_id
		  AND a.file_path = c.source_uri AND a.status = 'COMPLETED'
	)`

const IncompleteRedisChunkAnalysisSQL = `NOT c.ai_use_cloud_tasks AND ` + missingCompletedChunkSQL

const FailedCloudChunkAnalysisSQL = `c.ai_use_cloud_tasks AND c.ai_dispatched AND c.ai_check_at IS NULL
	AND EXISTS (
		SELECT 1 FROM chunk_analysis_results a
		WHERE a.profile_id = c.profile_id AND a.session_id = c.session_id
		  AND a.file_path = c.source_uri AND a.status = 'FAILED'
	)
	AND ` + missingCompletedChunkSQL

type ChunkMediaPreparation struct {
	ID               uint `gorm:"primaryKey"`
	RunID            uint
	ChunkID          uint
	UseCloudTasks    bool
	ExecutionBackend string
	CloudTaskCheckAt *time.Time
	SourceGeneration int64
	RecipeVersion    string
	ProfileKey       string
	ResolvedProfile  JSONDocument
	Timeline         JSONDocument
	Signature        JSONDocument
	State            string
	OutputObject     string
	OutputGeneration int64
	OutputBytes      int64
	Attempts         int
	DispatchVersion  int64
	NextAttemptAt    *time.Time
	LeaseToken       string
	LeaseExpiresAt   *time.Time
	SafeError        string
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

type AnalysisVideoPreparation struct {
	ID               uint `gorm:"primaryKey"`
	RunID            uint
	Backend          string
	ExecutionBackend string
	CloudTaskCheckAt *time.Time
	SourceObject     string
	SourceGeneration int64
	PresetVersion    string
	State            string
	OutputObject     string
	OutputGeneration int64
	OutputBytes      int64
	Pass2Checkpoint  JSONDocument         `gorm:"column:pass2_checkpoint" json:"-"`
	Pass2Batch       NullableJSONDocument `gorm:"column:pass2_batch" json:"-"`
	Pass2Cleanup     NullableJSONDocument `gorm:"column:pass2_cleanup" json:"-"`
	Attempts         int
	DispatchVersion  int64
	NextAttemptAt    *time.Time
	LeaseToken       string
	LeaseExpiresAt   *time.Time
	SafeError        string
	CreatedAt        time.Time
	UpdatedAt        time.Time
}
