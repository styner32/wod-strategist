import type { ActivitySummary } from "../../shared/activity";
import type { HeartRateSummary } from "../../shared/heartRateSummary";
import { apiClient } from "./api";

export interface MuscleLoads {
  shoulders_push?: number;
  upper_pull_grip?: number;
  posterior_chain?: number;
  quads_squat?: number;
  core_midline?: number;
  cardio_metabolic?: number;
  [key: string]: number | undefined;
}

export interface FatigueGuidance {
  state_code: string;
  advice_code: string;
  text_en: string;
  text_ko: string;
}

export interface AvailableSessionFatigue {
  status: "available";
  load_calculation_version?: number;
  sensor_status?: "none" | "applied" | "failed" | "pending" | string;
  heart_rate_adjusted: boolean;
  overall_score: number;
  state: "fresh" | "moderate" | "fatigued" | "exhausted" | string;
  state_ko: string;
  advice_code?: string;
  focus_muscles?: string[];
  muscles: MuscleLoads;
  guidance?: FatigueGuidance;
}

export interface InsufficientEvidenceSessionFatigue {
  status: "insufficient_evidence";
  load_calculation_version?: number;
  sensor_status?: "none" | "applied" | "failed" | "pending" | string;
  heart_rate_adjusted: boolean;
  overall_score?: null;
  state?: string;
  state_ko?: string;
  advice_code?: string;
  focus_muscles?: string[];
  muscles?: MuscleLoads;
  guidance?: FatigueGuidance;
}

export interface LegacySessionFatigue {
  status?: undefined;
  overall_score: number;
  state: "fresh" | "moderate" | "fatigued" | "exhausted" | string;
  state_ko: string;
  muscles: MuscleLoads;
  load_calculation_version?: number;
  sensor_status?: string;
  heart_rate_adjusted?: boolean;
  advice_code?: string;
  focus_muscles?: string[];
  guidance?: FatigueGuidance;
}

export type SessionFatigue =
  | AvailableSessionFatigue
  | InsufficientEvidenceSessionFatigue
  | LegacySessionFatigue;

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

export interface HistoryAnalysisSummary {
  status?: string;
  result?: { overview?: string };
  last_success?: { overview?: string };
}

export interface AnalysisResult {
  heart_rate?: HeartRateSummary;
  archived_at?: string | null;
  automatic_processing_cancelled_at?: string | null;
  id: number;
  session_id: string;
  profile_id?: number;
  analysis_type: string; // "wod" | "injury_supplement"
  workout_type?: string;
  wod_description?: string;
  workout_at?: string | null;
  input_status?: HistoryInputStatus;
  analysis_summary?: HistoryAnalysisSummary;
  status: string;
  output: string;
  injury_output?: string;
  highlight_segments?: string;
  session_score?: string;
  session_fatigue?: SessionFatigue;
  mobility_observations?: string;
  stretch_recommendations?: string;
  available_videos?: string[]; // ["merged", "hardsubbed", "encoded"]
  highlights?: HighlightResult[];
  activity_summary?: ActivitySummary;
  created_at: string;
  updated_at: string;
}

const inFlightHistoryRequests = new Map<string, Promise<AnalysisResult[]>>();
const sessionCache = new Map<string, AnalysisResult>();

export function cacheHistorySessions(profileId: number, items: AnalysisResult[]): void {
  for (const item of items) {
    if (item?.session_id) {
      sessionCache.set(`${profileId}:${item.session_id}`, item);
    }
  }
}

export function getCachedHistorySession(
  profileId: number,
  sessionId: string,
): AnalysisResult | undefined {
  return sessionCache.get(`${profileId}:${sessionId}`);
}

export async function fetchAnalysisHistory(
  profileId: number,
  limit?: number,
  missing?: HistoryMissingFilter,
): Promise<AnalysisResult[]> {
  const params = new URLSearchParams({ profile_id: String(profileId) });
  if (limit) {
    params.set("limit", String(limit));
  }
  if (missing) {
    params.set("missing", missing);
  }
  const key = params.toString();
  const existing = inFlightHistoryRequests.get(key);
  if (existing) {
    return existing;
  }
  const request = apiClient<AnalysisResult[]>(`/history?${key}`, {
    headers: { "X-Workout-Load-Schema": "1" },
  })
    .then((items) => {
      cacheHistorySessions(profileId, items);
      return items;
    })
    .finally(() => {
      if (inFlightHistoryRequests.get(key) === request) {
        inFlightHistoryRequests.delete(key);
      }
    });
  inFlightHistoryRequests.set(key, request);
  return request;
}

export interface HighlightResult {
  id: number;
  session_id: string;
  profile_id?: number;
  title: string;
  status: string; // PENDING, PROCESSING, COMPLETED, FAILED
  gcs_uri: string;
  music_gcs_uri: string;
  segments: string;
  duration_sec: number;
  output: string;
  created_at: string;
  updated_at: string;
}
