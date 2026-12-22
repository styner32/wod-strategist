import type { CaptureAssessment, ContextualCoaching } from "../../../shared/activity";
import type { WODTraining, WODTrainingLoad } from "../../../shared/wodTraining";
import type { HeartRateSummary } from "../../../shared/heartRateSummary";
import type { WorkoutShareContext } from "../../../shared/workoutShare";
import { api } from "./client";
import type { ConfirmPerformanceRecordsRequest, PerformanceBenchmarksResponse, PerformanceRecord, WorkoutProgressResponse } from "../../../shared/workoutProgress";

export interface RecognitionRecordEvaluation {
  record: PerformanceRecord;
  predicted_movements: { movement: string; reps: number }[];
  observed_complete_reps: number | null;
  movement_match: boolean | null;
  reps_delta: number | null;
  evidence_complete: boolean;
  status: "matched" | "mismatch" | "insufficient_evidence";
  gaps: { start_secs: number; end_secs: number; reason: string; clock?: string }[];
  source_refs: string[];
}

export interface RecognitionEvaluation {
  source_version: string;
  fingerprint: string;
  records: RecognitionRecordEvaluation[];
  summary: { total: number; matched: number; mismatch: number; insufficient_evidence: number };
}

export type RecognitionReviewStatus = "QUEUED" | "RUNNING" | "COMPLETED" | "PARTIAL" | "FAILED" | "CANCELLED";

export interface RecognitionReviewFinding {
  start_secs: number;
  end_secs: number;
  category: string;
  stage: string;
  difference: string;
  original_evidence: string;
  visual_evidence: string;
  possible_reason: string;
  limitations: string;
  evidence_level: "stored_fact" | "video_supported_hypothesis" | "undetermined";
}

export interface RecognitionReviewBatch {
  id: number;
  record_id: number;
  start_secs: number;
  end_secs: number;
  core_start_secs: number;
  core_end_secs: number;
  status: string;
  findings: RecognitionReviewFinding[];
  error?: string;
  input_tokens?: number | null;
  output_tokens?: number | null;
  total_tokens?: number | null;
}

export interface RecognitionReviewRun {
  id: number;
  status: RecognitionReviewStatus;
  source_version: string;
  evaluation_fingerprint: string;
  record_ids: number[];
  start_secs: number;
  end_secs: number;
  model: string;
  prompt_version: string;
  schema_version: string;
  batches: RecognitionReviewBatch[];
  outdated: boolean;
  evaluation?: RecognitionEvaluation;
  input_tokens?: number | null;
  output_tokens?: number | null;
  total_tokens?: number | null;
  duration_ms?: number;
  error?: string;
  created_at: string;
  updated_at: string;
}

export interface CreateRecognitionReviewRequest {
  record_ids: number[];
  start_secs: number;
  end_secs: number;
  source_version: string;
  evaluation_fingerprint: string;
  client_request_id: string;
}

export interface StretchRecommendation {
  stretch: string;
  target_area: string;
  reason: string;
  duration_hint?: string;
  caution?: string;
  provisional?: boolean;
}

export interface MuscleLoads {
  shoulders_push?: number;
  upper_pull_grip?: number;
  posterior_chain?: number;
  quads_squat?: number;
  core_midline?: number;
  cardio_metabolic?: number;
  [key: string]: number | undefined;
}

export interface SessionFatigueGuidance {
  state_code: string;
  state_label: string;
  advice_code: string;
  advice_label: string;
}

export interface SessionFatigue {
  status?: "available" | "insufficient_evidence" | string;
  load_calculation_version?: number;
  sensor_status?: string;
  heart_rate_adjusted?: boolean;
  overall_score?: number | null;
  state?: "fresh" | "moderate" | "fatigued" | "exhausted" | string;
  state_ko?: string;
  muscles?: MuscleLoads;
  guidance?: SessionFatigueGuidance;
}

export type HistoryMissingFilter = "any" | "effort" | "performance";

export interface HistoryInputStatus {
  effort_eligible: boolean;
  effort: number | null;
  effort_missing: boolean;
  exercise_interval_count: number;
  confirmed_interval_count: number;
  needs_confirmation_count: number;
  performance_missing: boolean;
}

export interface AnalysisResult {
  analysis_type?: string;
  available_videos?: string[];
  analysis_summary?: import("./enrichment").AnalysisSummary;
  heart_rate?: HeartRateSummary;
  input_status?: HistoryInputStatus;
  id: number;
  session_id: string;
  profile_id: number;
  status: string;
  workout_type: string;
  output: string;
  injury_output?: string;
  highlight_segments?: string;
  session_score?: string;
  session_fatigue?: SessionFatigue;
  mobility_observations?: string;
  stretch_recommendations?: string;
  created_at: string;
  updated_at: string;
  archived_at: string | null;
  automatic_processing_cancelled_at?: string | null;
  wod_description?: string;
  workout_at?: string | null;
  workout_at_source?: string | null;
  sensor_version?: number;
  sensor_state?: string;
  sensor_summary?: Record<string, unknown>;
}

export interface ChunkAnalysisResult {
  id: number;
  session_id: string;
  profile_id: number;
  status: string;
  gcs_uri?: string;
  file_path?: string;
  output: string;
  exercise_type?: string | null;
  observed_signals?: string | Record<string, unknown> | null;
  start_secs?: number | null;
  end_secs?: number | null;
  media_start_secs?: number | null;
  media_end_secs?: number | null;
  heart_rate_bpm: number;
  workout_confidence?: number | null;
  target_confidence?: number | null;
  target_cues?: string | Record<string, unknown> | null;
  motion_score?: number | null;
  skip_reason?: string;
  capture_assessment?: CaptureAssessment | null;
  contextual_coaching?: ContextualCoaching | null;
  structured_inference?: StructuredChunkInference | null;
  updated_at?: string;
  created_at: string;
}

export interface StructuredChunkInference {
  evidence_id?: string;
  schema_version?: string;
  activity_state?: string;
  observed_movement_name?: string | null;
  movement_confidence?: number | null;
  visible_evidence?: unknown;
  alternative_movement_names?: string[];
  fatigue_state?: string | null;
  fatigue_confidence?: number | null;
  coverage_status?: string;
  [key: string]: unknown;
}

export interface SessionAnalysisResponse {
  session_id: string;
  wod_description?: string;
  analysis?: AnalysisResult | null;
  chunk_preparation?: {
    can_retry: boolean;
    retry_pending?: boolean;
    retry_stage?: "chunk_preparation" | "chunk_analysis" | "merge" | "analysis_preparation" | "analysis" | "redis";
    ai_cloud_tasks?: number;
    ai_redis?: number;
    coordinate_execution_backend?: "redis" | "cloud_tasks";
    merge_execution_backend?: "redis" | "cloud_run_jobs";
    analysis_preparation_execution_backend?: "redis" | "cloud_tasks" | "cloud_run_jobs";
    video_analysis_execution_backend?: "redis" | "cloud_tasks";
    pass2_poll_execution_backend?: "redis" | "cloud_tasks";
    pass2_segment_execution_backend?: "redis" | "cloud_tasks";
    finalize_execution_backend?: "redis" | "cloud_tasks";
  };
  chunks?: ChunkAnalysisResult[];
  feedback?: AnalysisFeedback[];
  movement_hints?: string[];
  additional_observed_movements?: string[];
  coverage_status?: string;
  corrections_updated_at?: string | null;
}

export type FeedbackTargetType = "session" | "chunk";

export interface FeedbackCorrection {
  accurate?: boolean;
  movement_name?: string | null;
  activity_state?: string | null;
  fatigue_state?: string | null;
}

export interface AnalysisFeedback {
  id: number;
  session_id: string;
  profile_id?: number;
  feedback_key?: string;
  target_type: FeedbackTargetType;
  target_id?: number | null;
  chunk_id?: number | null;
  category: string;
  correction?: FeedbackCorrection | null;
  corrected_movement?: string | null;
  corrected_activity_state?: string | null;
  corrected_fatigue_state?: string | null;
  note?: string | null;
  original_prediction?: Record<string, unknown> | null;
  consent_to_improve?: boolean;
  revision: number;
  reanalysis_run_id?: number | null;
  source_reanalysis_run_id?: number | null;
  retracted?: boolean;
  retracted_at?: string | null;
  created_at: string;
  updated_at?: string;
}

export interface FeedbackCreateRequest {
  target_type: FeedbackTargetType;
  chunk_id?: number;
  category: string;
  correction?: FeedbackCorrection;
  note?: string;
  client_request_id: string;
  consent_to_improve?: boolean;
  reanalysis_run_id?: number;
}

export interface FeedbackUpdateRequest {
  client_request_id: string;
  expected_revision: number;
  category?: string;
  correction: FeedbackCorrection;
  note?: string;
  consent_to_improve?: boolean;
  reanalysis_run_id?: number;
}

export type ReanalysisStatus =
  | "QUEUED"
  | "RUNNING"
  | "COMPLETED"
  | "FAILED"
  | "CANCELLED"
  | "VIDEO_UNAVAILABLE"
  | "INTERVAL_UNAVAILABLE";

export interface ChunkReanalysisCandidate {
  exercise_type?: string | null;
  output?: string;
  observed_signals?: Record<string, unknown> | null;
  structured_inference?: StructuredChunkInference | null;
  [key: string]: unknown;
}

export interface ReanalysisTokenUsage {
  prompt_tokens?: number;
  candidate_tokens?: number;
  total_tokens?: number;
}

export interface ChunkReanalysisRun {
  id?: number;
  run_id?: number;
  task_id?: string;
  session_id?: string;
  chunk_id?: number;
  status: ReanalysisStatus;
  source_kind?: "session_video" | "chunk";
  media_start_secs?: number | null;
  media_end_secs?: number | null;
  candidate?: ChunkReanalysisCandidate | null;
  candidate_result?: ChunkReanalysisCandidate | null;
  candidate_output?: string | null;
  candidate_exercise_type?: string | null;
  model?: string | null;
  prompt_version?: string | null;
  prompt_hash?: string | null;
  schema_version?: string | null;
  input_tokens?: number | null;
  output_tokens?: number | null;
  token_usage?: ReanalysisTokenUsage | null;
  duration_ms?: number | null;
  error?: string | null;
  created_at?: string;
  started_at?: string | null;
  completed_at?: string | null;
  updated_at?: string;
}

export interface CreateChunkReanalysisResponse {
  run_id: number;
  task_id: string;
  status: ReanalysisStatus;
}

export interface CreateBatchChunkReanalysisResponse {
  queued_runs: Array<{
    chunk_id: number;
    run_id: number;
    task_id: string;
    status: ReanalysisStatus;
  }>;
  failures: Array<{
    chunk_id: number;
    error: string;
  }>;
}

export type SessionReanalysisStatus =
  | "QUEUED"
  | "RUNNING"
  | "COMPLETED"
  | "FAILED"
  | "CANCELLED"
  | "VIDEO_UNAVAILABLE"
  | "CONTEXT_UNAVAILABLE";

export interface SessionReanalysisCandidate {
  output: string;
  workout_type?: string;
  session_score?: string;
  highlight_segments?: string | unknown[];
}

export interface SessionReanalysisRun {
  id: number;
  session_id: string;
  task_id?: string;
  status: SessionReanalysisStatus;
  candidate?: SessionReanalysisCandidate | null;
  wod_description?: string | null;
  model?: string | null;
  prompt_version?: string | null;
  prompt_hash?: string | null;
  schema_version?: string | null;
  input_tokens?: number | null;
  output_tokens?: number | null;
  token_usage?: ReanalysisTokenUsage | null;
  duration_ms?: number | null;
  error?: string | null;
  created_at: string;
  started_at?: string | null;
  completed_at?: string | null;
  updated_at?: string;
}

export interface SessionReanalysisReadiness {
  can_create: boolean;
  active_chunk_runs: number;
  video_available: boolean;
  active_session_run_id?: number | null;
  blocked_reason?: string | null;
}

export interface SessionReanalysisListResponse {
  runs: SessionReanalysisRun[];
  readiness: SessionReanalysisReadiness;
}

export interface CreateSessionReanalysisResponse {
  run_id: number;
  task_id: string;
  status: SessionReanalysisStatus;
}

export interface ChunkPlayUrlResponse {
  session_id?: string;
  chunk_id?: number;
  play_url?: string;
  download_url?: string;
  source_kind?: "session_video" | "chunk";
  media_start_secs?: number | null;
  media_end_secs?: number | null;
  expires_at?: string;
}

export type FeedbackListResponse =
  | AnalysisFeedback[]
  | {
      current: AnalysisFeedback[];
      history: AnalysisFeedback[];
      has_active_corrections: boolean;
    };

export interface FeedbackMutationResponse {
  feedback: AnalysisFeedback;
}

export type ReanalysisListResponse =
  | ChunkReanalysisRun[]
  | { runs: ChunkReanalysisRun[] };

export interface VideoDownloadResponse {
  session_id: string;
  kind: VideoKind;
  download_url: string;
  filename: string;
  expires_at: string;
}

export type VideoKind = "merged" | "hardsubbed" | "encoded";

export interface HardsubStatus {
  status: "none" | "pending" | "running" | "failed" | "completed" | "skipped";
  run_id: string;
  execution_backend?: "" | "cloud_tasks" | "redis";
  available: boolean;
  enable_tts: boolean;
  error?: string;
}

export interface InjuryAnalysisStatus {
  status: "none" | "pending" | "running" | "failed" | "completed";
  run_id: string;
  execution_backend?: "" | "cloud_tasks" | "redis";
  available: boolean;
  injuries: string[];
  error?: string;
}

export const historyApi = {
  getWorkoutShareContext: (sessionId: string, profileId: number, timezone: string, signal?: AbortSignal) =>
    api.get<WorkoutShareContext>(`/sessions/${encodeURIComponent(sessionId)}/share-context?${new URLSearchParams({ profile_id: String(profileId), timezone })}`, { signal }),
  getRecognitionEvaluation: (sessionId: string) => api.get<RecognitionEvaluation>(`/sessions/${encodeURIComponent(sessionId)}/recognition-evaluation`),
  createRecognitionReview: (sessionId: string, body: CreateRecognitionReviewRequest) => api.post<{ run_id: number; status: RecognitionReviewStatus }>(`/sessions/${encodeURIComponent(sessionId)}/recognition-reviews`, body),
  listRecognitionReviews: (sessionId: string) => api.get<{ runs: RecognitionReviewRun[]; active_run_id?: number | null }>(`/sessions/${encodeURIComponent(sessionId)}/recognition-reviews`),
  getRecognitionReview: (sessionId: string, runId: number) => api.get<RecognitionReviewRun>(`/sessions/${encodeURIComponent(sessionId)}/recognition-reviews/${runId}`),
  getWorkoutProgress: (sessionId: string) => api.get<WorkoutProgressResponse>(`/sessions/${encodeURIComponent(sessionId)}/workout-progress`),
  confirmPerformanceRecords: (sessionId: string, body: ConfirmPerformanceRecordsRequest) => api.put<WorkoutProgressResponse>(`/sessions/${encodeURIComponent(sessionId)}/performance-records`, body),
  getPerformanceBenchmarks: (profileId: number, movement: string) => api.get<PerformanceBenchmarksResponse>(`/performance-benchmarks?${new URLSearchParams({ profile_id: String(profileId), movement })}`),
  archive: (id: number) => api.post<{ message: string }>(`/history/${id}/archive`),
  unarchive: (id: number) => api.post<{ message: string }>(`/history/${id}/unarchive`),
  list: (profileId: number, beforeId?: number, limit?: number, archived = false, missing?: HistoryMissingFilter) => {
    const params = new URLSearchParams();
    params.append("profile_id", String(profileId));
    if (archived) params.append("archived", "true");
    if (missing) params.append("missing", missing);
    if (beforeId !== undefined) {
      params.append("before_id", String(beforeId));
    }
    if (limit !== undefined) {
      params.append("limit", String(limit));
    }
    return api.get<AnalysisResult[]>(`/history?${params.toString()}`);
  },

  getAnalysis: (sessionId: string) =>
    api.get<AnalysisResult[]>(`/analysis/${sessionId}`),

  getChunkAnalysis: (sessionId: string) =>
    api.get<ChunkAnalysisResult[]>(`/chunk-analysis/${sessionId}`),

  getSessionAnalysis: (sessionId: string) =>
    api.get<SessionAnalysisResponse>(`/sessions/${sessionId}/analysis`),

  retryChunkPreparation: (sessionId: string, profileId: number) =>
    api.post<{ task_id: string; session_id: string }>(
      "/retry-analysis",
      { session_id: sessionId, profile_id: profileId },
    ),

  getMovementSuggestions: () => api.get<string[]>("/movements"),

  listFeedback: (sessionId: string) =>
    api.get<FeedbackListResponse>(`/sessions/${sessionId}/feedback`),

  createFeedback: (sessionId: string, body: FeedbackCreateRequest) =>
    api.post<FeedbackMutationResponse>(`/sessions/${sessionId}/feedback`, body),

  updateFeedback: (
    sessionId: string,
    feedbackId: number,
    body: FeedbackUpdateRequest,
  ) =>
    api.patch<FeedbackMutationResponse>(
      `/sessions/${sessionId}/feedback/${feedbackId}`,
      body,
    ),

  deleteFeedback: (
    sessionId: string,
    feedbackId: number,
    expectedRevision: number,
    clientRequestId: string,
  ) =>
    api.delete<FeedbackMutationResponse>(
      `/sessions/${sessionId}/feedback/${feedbackId}`,
      {
        client_request_id: clientRequestId,
        expected_revision: expectedRevision,
      },
    ),

  getChunkPlayUrl: (sessionId: string, chunkId: number) =>
    api.get<ChunkPlayUrlResponse>(
      `/sessions/${sessionId}/chunks/${chunkId}/play-url`,
    ),

  createChunkReanalysis: (
    sessionId: string,
    chunkId: number,
    clientRequestId: string,
    appearanceHints?: string,
    model?: string,
    reusePrevious?: boolean,
  ) =>
    api.post<CreateChunkReanalysisResponse>(
      `/sessions/${sessionId}/chunks/${chunkId}/reanalyses`,
      {
        client_request_id: clientRequestId,
        ...(appearanceHints ? { appearance_hints: appearanceHints } : {}),
        ...(model ? { model } : {}),
        ...(reusePrevious !== undefined ? { reuse_previous: reusePrevious } : {}),
      },
    ),

  createBatchChunkReanalysis: (
    sessionId: string,
    chunkIds: number[],
    clientRequestId: string,
    appearanceHints?: string,
    reusePrevious: boolean = true,
  ) =>
    api.post<CreateBatchChunkReanalysisResponse>(
      `/sessions/${sessionId}/chunks/batch-reanalyses`,
      {
        client_request_id: clientRequestId,
        chunk_ids: chunkIds,
        reuse_previous: reusePrevious,
        ...(appearanceHints ? { appearance_hints: appearanceHints } : {}),
      },
    ),

  listChunkReanalyses: (sessionId: string, chunkId: number) =>
    api.get<ReanalysisListResponse>(
      `/sessions/${sessionId}/chunks/${chunkId}/reanalyses`,
    ),

  getChunkReanalysis: (sessionId: string, chunkId: number, runId: number) =>
    api.get<ChunkReanalysisRun>(
      `/sessions/${sessionId}/chunks/${chunkId}/reanalyses/${runId}`,
    ),

  createSessionReanalysis: (
    sessionId: string,
    clientRequestId: string,
    appearanceHints?: string,
    model?: string,
    wodDescription?: string,
    wodStartSecs?: number | null,
  ) =>
    api.post<CreateSessionReanalysisResponse>(
      `/sessions/${sessionId}/reanalyses`,
      {
        client_request_id: clientRequestId,
        ...(appearanceHints ? { appearance_hints: appearanceHints } : {}),
        ...(model ? { model } : {}),
        ...(wodDescription !== undefined ? { wod_description: wodDescription } : {}),
        ...(wodStartSecs !== undefined ? { wod_start_secs: wodStartSecs } : {}),
      },
    ),

  applySessionReanalysis: (sessionId: string, runId: number) =>
    api.post<ApplySessionReanalysisResponse>(
      `/sessions/${sessionId}/reanalyses/${runId}/apply`,
      {},
    ),

  getWODTraining: (sessionId: string) => api.get<WODTraining>(`/sessions/${sessionId}/wod-training`),
  updateWODEffort: (sessionId: string, effort: number) => api.put<WODTraining>(`/sessions/${sessionId}/effort`, { effort }),
  getWODTrainingLoad: (profileId: number) => api.get<WODTrainingLoad>(`/wod-training-load?profile_id=${profileId}&timezone=${encodeURIComponent(Intl.DateTimeFormat().resolvedOptions().timeZone)}`),

  getSessionCost: (sessionId: string) =>
    api.get<SessionCostResponse>(`/sessions/${sessionId}/cost`),

  getTotalCost: (profileId?: number) =>
    api.get<TotalCostResponse>(
      profileId ? `/analytics/cost?profile_id=${profileId}` : `/analytics/cost`,
    ),

  listSessionReanalyses: (sessionId: string) =>
    api.get<SessionReanalysisListResponse>(`/sessions/${sessionId}/reanalyses`),

  getSessionReanalysis: (sessionId: string, runId: number) =>
    api.get<SessionReanalysisRun>(`/sessions/${sessionId}/reanalyses/${runId}`),

  getVideoDownloadUrl: (
    sessionId: string,
    profileId: number,
    kind: VideoKind = "merged",
  ) =>
    api.get<VideoDownloadResponse>(
      `/video-download/${sessionId}?profile_id=${profileId}&kind=${kind}`,
    ),

  getHardsubStatus: (sessionId: string, profileId: number) =>
    api.get<HardsubStatus>(
      `/sessions/${encodeURIComponent(sessionId)}/hardsub-status?profile_id=${profileId}`,
    ),

  generateHardsub: (sessionId: string, profileId: number, enableTts: boolean) =>
    api.post<{ task_id: string; session_id: string; message: string }>(
      "/generate-hardsub",
      { session_id: sessionId, profile_id: profileId, enable_tts: enableTts },
    ),

  getInjuryStatus: (sessionId: string, profileId: number) =>
    api.get<InjuryAnalysisStatus>(
      `/sessions/${encodeURIComponent(sessionId)}/injury-status?profile_id=${profileId}`,
    ),

  resumeInjuryAnalysis: (sessionId: string, profileId: number, expectedRunId: string) =>
    api.post<{ task_id: string; session_id: string; message: string }>(
      `/sessions/${encodeURIComponent(sessionId)}/injury-analysis/resume`,
      { profile_id: profileId, expected_run_id: expectedRunId },
    ),

  getRelatedWods: (sessionId: string, profileId: number) =>
    api.get<RelatedWODsResponse>(
      `/related-wods?session_id=${encodeURIComponent(sessionId)}&profile_id=${profileId}`,
    ),

  getSensorTimeline: (sessionId: string, profileId: number) =>
    api.get<SensorTimelineResponse>(
      `/sessions/${encodeURIComponent(sessionId)}/sensor-timeline?profile_id=${profileId}`,
    ),

  reprocessSensor: (sessionId: string, profileId: number) =>
    api.post<{ accepted: boolean; session_id: string; state: string }>(
      `/sessions/${encodeURIComponent(sessionId)}/sensor-reprocess`,
      { profile_id: profileId },
    ),
};

export interface CostBreakdownItem {
  thinking_tokens?: number;
  tool_use_tokens?: number;
  cached_tokens?: number;
  unmeasured_calls?: number;
  unpriced_calls?: number;
  key: string;
  prompt_tokens: number;
  candidate_tokens: number;
  total_tokens: number;
  cost_usd: number;
  cost_krw: number;
}

export interface CostStageDurationItem {
  stage: string;
  duration_ms: number;
  api_calls: number;
}

export interface SessionCostResponse {
  thinking_tokens?: number;
  tool_use_tokens?: number;
  cached_tokens?: number;
  unmeasured_calls?: number;
  unpriced_calls?: number;
  session_id: string;
  prompt_tokens: number;
  candidate_tokens: number;
  total_tokens: number;
  cost_usd: number;
  cost_krw: number;
  total_duration_ms?: number;
  by_task_type: CostBreakdownItem[];
  by_model: CostBreakdownItem[];
  by_stage?: CostStageDurationItem[];
}

export interface TotalCostResponse {
  thinking_tokens?: number;
  tool_use_tokens?: number;
  cached_tokens?: number;
  unmeasured_calls?: number;
  unpriced_calls?: number;
  prompt_tokens: number;
  candidate_tokens: number;
  total_tokens: number;
  cost_usd: number;
  cost_krw: number;
}

export interface ApplySessionReanalysisResponse {
  session_id: string;
  run_id: number;
  applied_at: string;
}

export interface NormalizedMovement {
  movement: string;
  weight_raw?: string;
  weight_kg?: number | null;
  reps?: string;
  is_main: boolean;
}

export interface RelatedWODItem {
  session_id: string;
  analysis_id: number;
  created_at: string;
  wod_description: string;
  movement: NormalizedMovement;
  session_score?: string;
  score: number;
  score_parts?: {
    recency: number;
    weight: number;
    main: number;
  };
}

export interface RelatedWODsResponse {
  query: {
    movement: string;
    weight_kg?: number | null;
    source_session_id: string;
  };
  related: RelatedWODItem[];
}

export type SampleStatus =
  | "valid"
  | "missing"
  | "insufficient"
  | "invalid"
  | "paused";

export interface TimelineValue {
  value: number | null;
  status: SampleStatus;
  reason?: string;
}

export interface SensorTimelinePoint {
  start_ms: number;
  end_ms: number;
  heart_rate_bpm: TimelineValue;
  acc_magnitude_std_g: TimelineValue;
}

export interface TimelineGap {
  start_ms: number;
  end_ms: number;
  channel: "heart_rate" | "acc" | "both";
  reason: string;
}

export interface TimelinePause {
  start_ms: number;
  end_ms: number;
}

export interface SensorTimelineData {
  schema_version: 1;
  clock: "capture_clock";
  bucket_ms: number;
  duration_ms: number;
  source: {
    sensor_version: string;
    request_id: string;
    source_generation: string;
    hr_calculation_version: number;
  };
  points: SensorTimelinePoint[];
  gaps: TimelineGap[];
  pauses: TimelinePause[];
}

export interface VideoMappingSegment {
  capture_start_ms: number;
  capture_end_ms: number;
  media_start_ms: number;
  media_end_ms: number;
}

export interface VideoMapping {
  kind: "merged";
  method: "chunk_linear";
  segments: VideoMappingSegment[];
}

export interface SensorTimelineResponse {
  status:
    | "none"
    | "pending"
    | "completed"
    | "limited"
    | "failed"
    | "unavailable";
  reason?: string;
  timeline: SensorTimelineData | null;
  video_mapping: VideoMapping;
}

