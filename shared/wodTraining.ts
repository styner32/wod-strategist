import type { HeartRateSummary } from "./heartRateSummary";

export interface WODStart {
  elapsed_seconds?: number;
  seconds: number | null;
  end_seconds: number | null;
  status: "confirmed" | "unresolved";
  source: "video" | "manual";
  evidence: string;
}
export interface WODScore {
  evaluation_version: number;
  overall: number | null;
  form: number | null;
  intensity: number | null;
  consistency: number | null;
  wod_start: WODStart;
  evidence_status: string;
  observation_coverage?: number | null;
  observed_seconds?: number | null;
  unobserved_seconds?: number | null;
}
export interface WODTraining {
  eligible: boolean;
  effort: number | null;
  wod_start: WODStart | null;
  session_load: number | null;
  score: WODScore | null;
}
export interface WODLoadWindow {
  days: number;
  total: number;
  daily_average: number;
  included: number;
  missing_effort: number;
  missing_duration: number;
}
export interface WODTrainingLoad {
  comparison: {
    seven: WODLoadWindow;
    twenty_eight: WODLoadWindow;
    change_percent: number | null;
    status: "available" | "collecting_baseline" | "incomplete_records" | "no_baseline";
    tracking_started_at: string;
  };
  missing_workout_time: number;
  /** Legacy WODs in the tracking period whose version-1 reanalysis was not applied. */
  unevaluated_legacy_workouts?: number;
  timezone: string;
}
export function newWODScore(raw?: string): WODScore | undefined {
  try { const s = JSON.parse(raw || "{}"); return s.evaluation_version === 1 ? s : undefined; }
  catch { return undefined; }
}

/**
 * Formats continuous observation coverage (0..1) as a percent string without
 * hiding partial gaps via rounding to 100% or non-zero coverage to 0%.
 */
export function formatObservationCoveragePercent(coverage?: number | null): string | null {
  if (coverage == null || !Number.isFinite(coverage)) return null;
  const clamped = Math.min(1, Math.max(0, coverage));
  let pct = Math.round(clamped * 1000) / 10;
  if (clamped < 1 && pct === 100) pct = 99.9;
  if (clamped > 0 && pct === 0) pct = 0.1;
  return Number.isInteger(pct) ? `${pct}%` : `${pct.toFixed(1)}%`;
}

/**
 * Formats positive unobserved duration in seconds rounded to one decimal place.
 */
export function formatUnobservedSeconds(seconds?: number | null): string | null {
  if (seconds == null || !Number.isFinite(seconds) || seconds <= 0) return null;
  const rounded = Math.round(seconds * 10) / 10;
  if (rounded <= 0) return null;
  return Number.isInteger(rounded) ? String(rounded) : rounded.toFixed(1);
}

export interface SuggestedWODEffort {
  effort: number;
  source: "sensor" | "ai";
  rawIntensity: number;
}

function clampEffortScore(rawZeroToHundred: number): number {
  return Math.min(10, Math.max(1, Math.round(rawZeroToHundred / 10)));
}

/**
 * Computes a UI-only suggested RPE (1..10) from objective intensity signals
 * without modifying or substituting for stored `sessions.effort`.
 */
export function suggestWODEffort(
  heartRate?: HeartRateSummary | null,
  sessionScoreRaw?: string | null,
  parsedScore?: WODScore | null,
): SuggestedWODEffort | null {
  const hybrid = heartRate?.hybrid;
  if (
    heartRate &&
    (heartRate.calculation_version ?? 0) >= 3 &&
    hybrid &&
    hybrid.hybrid_intensity != null &&
    Number.isFinite(hybrid.hybrid_intensity) &&
    hybrid.data_coverage >= 0.5 &&
    hybrid.valid_hybrid_seconds >= 60
  ) {
    return {
      effort: clampEffortScore(hybrid.hybrid_intensity),
      source: "sensor",
      rawIntensity: Math.round(hybrid.hybrid_intensity),
    };
  }

  const score = parsedScore ?? newWODScore(sessionScoreRaw ?? undefined);
  if (score?.intensity != null && Number.isFinite(score.intensity)) {
    return {
      effort: clampEffortScore(score.intensity),
      source: "ai",
      rawIntensity: Math.round(score.intensity),
    };
  }

  return null;
}
/**
 * A session is a WOD unless its stored workout type, or the type prefix of a
 * current (`WARMUP-YYYYMMDD-{ULID}`) or legacy (`P{id}-WARMUP-YYYY-MM-DD-HH-MM`)
 * session ID, names another workout type.
 */
export function isWodWorkout(sessionId: string, workoutType?: string): boolean {
  const normalized = workoutType?.trim().toLowerCase();
  if (normalized) return normalized === "wod";
  return !/^(?:P\d+-)?(WARMUP|ACCESSORY|COOLDOWN)-/i.test(sessionId);
}
export function wodSeconds(seconds: number | null | undefined): string {
  if (seconds == null) return "—";
  return `${Math.floor(seconds / 60)}:${Math.floor(seconds % 60).toString().padStart(2, "0")}`;
}

/**
 * Parses a start timestamp in `MM:SS`, `HH:MM:SS` (with optional fractional seconds),
 * or plain non-negative seconds (e.g. `"135"`, `"135.5"`, `"135s"`).
 * Returns `null` if empty or invalid.
 */
export function parseStartTimestamp(raw: string): number | null {
  const trimmed = raw.trim();
  if (!trimmed) return null;

  if (trimmed.includes(":")) {
    const parts = trimmed.split(":");
    if (parts.length === 2) {
      const [minsStr, secsStr] = parts;
      if (!/^\d+$/.test(minsStr) || !/^\d+(?:\.\d+)?$/.test(secsStr)) return null;
      const mins = Number(minsStr);
      const secs = Number(secsStr);
      if (!Number.isFinite(mins) || !Number.isFinite(secs) || secs >= 60) return null;
      return Math.round((mins * 60 + secs) * 1000) / 1000;
    }
    if (parts.length === 3) {
      const [hoursStr, minsStr, secsStr] = parts;
      if (!/^\d+$/.test(hoursStr) || !/^\d+$/.test(minsStr) || !/^\d+(?:\.\d+)?$/.test(secsStr)) return null;
      const hours = Number(hoursStr);
      const mins = Number(minsStr);
      const secs = Number(secsStr);
      if (!Number.isFinite(hours) || !Number.isFinite(mins) || !Number.isFinite(secs) || mins >= 60 || secs >= 60) {
        return null;
      }
      return Math.round((hours * 3600 + mins * 60 + secs) * 1000) / 1000;
    }
    return null;
  }

  const clean = trimmed.replace(/s$/i, "");
  if (!/^\d+(?:\.\d+)?$/.test(clean)) return null;
  const val = Number(clean);
  if (!Number.isFinite(val) || val < 0) return null;
  return Math.round(val * 1000) / 1000;
}

/**
 * Formats seconds as `MM:SS` (or `MM:SS.d` when fractional) for timestamp input fields.
 */
export function formatStartTimestamp(seconds: number): string {
  if (!Number.isFinite(seconds) || seconds < 0) return "00:00";
  const rounded = Math.round(seconds * 10) / 10;
  const wholeMinutes = Math.floor(rounded / 60);
  const remSeconds = Math.round((rounded - wholeMinutes * 60) * 10) / 10;
  const wholeSecs = Math.floor(remSeconds);
  const tenths = Math.round((remSeconds - wholeSecs) * 10);
  const mm = String(wholeMinutes).padStart(2, "0");
  const ss = String(wholeSecs).padStart(2, "0");
  return tenths > 0 ? `${mm}:${ss}.${tenths}` : `${mm}:${ss}`;
}
