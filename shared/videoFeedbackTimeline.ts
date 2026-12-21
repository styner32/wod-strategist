import type { CaptureAssessment, ContextualCoaching } from "./activity";

export type ObservedOutcome = "good" | "needs_work" | "fatigue";
export type VideoFeedbackSource = "realtime" | "observed";
export type VideoFeedbackFilter = "all" | "realtime" | "observed";

export interface VideoFeedbackChunkInput {
  id: number;
  status: string;
  output?: string | null;
  exercise_type?: string | null;
  heart_rate_bpm?: number | null;
  media_start_secs?: number | null;
  media_end_secs?: number | null;
  start_secs?: number | null;
  end_secs?: number | null;
  capture_assessment?: CaptureAssessment | null;
  contextual_coaching?: ContextualCoaching | null;
  skip_reason?: string | null;
}

export interface VideoFeedbackHighlightObservationInput {
  startSeconds: number;
  endSeconds: number;
  type: string;
  reason?: string;
}

export interface VideoFeedbackHighlightInput {
  startSeconds: number;
  endSeconds: number;
  type: string;
  movement?: string;
  reason?: string;
  version?: number;
  observations?: VideoFeedbackHighlightObservationInput[];
}

export interface VideoFeedbackItem {
  id: string;
  source: VideoFeedbackSource;
  startSecs: number | null;
  endSecs: number | null;
  isMapped: boolean;
  movement?: string;
  hasContent: boolean;
  // Realtime chunk fields
  chunkId?: number;
  coachingText?: string;
  baseCoachingText?: string;
  isContextual?: boolean;
  captureAdvice?: string;
  captureIssue?: string;
  heartRateBpm?: number;
  skipReason?: string;
  // Observed post-hoc outcome fields (no confidence, verified, or evaluation prose)
  outcome?: ObservedOutcome;
  observationText?: string;
}

function isValidMediaRange(
  start: number | null | undefined,
  end: number | null | undefined,
): start is number {
  return (
    typeof start === "number" &&
    typeof end === "number" &&
    Number.isFinite(start) &&
    Number.isFinite(end) &&
    start >= 0 &&
    end > start
  );
}

function normalizeLabel(value: string | null | undefined): string | undefined {
  if (typeof value !== "string") return undefined;
  const trimmed = value.trim();
  if (!trimmed || trimmed.toUpperCase() === "[NO_EXERCISE]") return undefined;
  return trimmed;
}

function cleanBaseCoaching(output: string | null | undefined): string | undefined {
  if (typeof output !== "string") return undefined;
  const withoutCodeBlocks = output.replace(/```[\s\S]*?```/g, "").trim();
  if (!withoutCodeBlocks) return undefined;

  let text = withoutCodeBlocks;
  if (withoutCodeBlocks.startsWith("{")) {
    try {
      const parsed = JSON.parse(withoutCodeBlocks) as Record<string, unknown>;
      if (parsed && typeof parsed === "object" && !Array.isArray(parsed)) {
        const candidate = parsed.coaching_feedback ?? parsed.feedback;
        if (typeof candidate === "string") {
          text = candidate.trim();
        }
      }
    } catch {
      // Keep non-JSON text as-is.
    }
  }

  return normalizeLabel(text);
}

function pickLocalizedText(
  localized: { ko?: string; en?: string } | undefined | null,
  locale: string,
): string | undefined {
  if (!localized) return undefined;
  const primary = locale === "ko" ? localized.ko : localized.en;
  const fallback = locale === "ko" ? localized.en : localized.ko;
  const primaryTrimmed = typeof primary === "string" ? primary.trim() : "";
  if (primaryTrimmed) return primaryTrimmed;
  const fallbackTrimmed = typeof fallback === "string" ? fallback.trim() : "";
  return fallbackTrimmed || undefined;
}

function mapObservationTypeToOutcome(type: string): ObservedOutcome | undefined {
  switch (type) {
    case "positive_form":
      return "good";
    case "form_issue":
      return "needs_work";
    case "fatigue_onset":
      return "fatigue";
    default:
      return undefined;
  }
}

function mapLegacyHighlightTypeToOutcome(type: string): ObservedOutcome | undefined {
  switch (type) {
    case "best_form":
      return "good";
    case "worst_form":
      return "needs_work";
    case "fatigue_point":
      return "fatigue";
    default:
      return undefined;
  }
}

function compareItems(a: VideoFeedbackItem, b: VideoFeedbackItem): number {
  if (a.isMapped !== b.isMapped) return a.isMapped ? -1 : 1;
  if (!a.isMapped && !b.isMapped) {
    return (a.chunkId ?? 0) - (b.chunkId ?? 0) || a.id.localeCompare(b.id);
  }
  const startDiff = (a.startSecs ?? 0) - (b.startSecs ?? 0);
  if (startDiff !== 0) return startDiff;
  if (a.source !== b.source) return a.source === "realtime" ? -1 : 1;
  const endDiff = (a.endSecs ?? 0) - (b.endSecs ?? 0);
  if (endDiff !== 0) return endDiff;
  return a.id.localeCompare(b.id);
}

export function buildVideoFeedbackTimeline(
  chunks: VideoFeedbackChunkInput[],
  highlights: VideoFeedbackHighlightInput[],
  locale = "ko",
): VideoFeedbackItem[] {
  const items: VideoFeedbackItem[] = [];

  for (const chunk of chunks) {
    if (chunk.status?.toUpperCase() !== "COMPLETED") continue;

    // Never fall back to capture-clock start_secs/end_secs for merged media sync.
    const isMapped = isValidMediaRange(chunk.media_start_secs, chunk.media_end_secs);
    const startSecs = isMapped ? chunk.media_start_secs! : null;
    const endSecs = isMapped ? chunk.media_end_secs! : null;

    const baseCoaching = cleanBaseCoaching(chunk.output);
    const contextualText =
      chunk.contextual_coaching?.current_chunk_id === chunk.id
        ? pickLocalizedText(chunk.contextual_coaching.text, locale)
        : undefined;

    const isContextual = Boolean(contextualText);
    const coachingText = contextualText ?? baseCoaching;
    const baseCoachingText =
      isContextual && baseCoaching && baseCoaching !== coachingText
        ? baseCoaching
        : undefined;

    const captureAdvice =
      chunk.capture_assessment?.state === "needs_adjustment"
        ? pickLocalizedText(chunk.capture_assessment.advice, locale)
        : undefined;
    const captureIssue =
      captureAdvice && typeof chunk.capture_assessment?.issue === "string"
        ? chunk.capture_assessment.issue.trim() || undefined
        : undefined;

    const movement = normalizeLabel(chunk.exercise_type);
    const heartRateBpm =
      typeof chunk.heart_rate_bpm === "number" &&
      Number.isFinite(chunk.heart_rate_bpm) &&
      chunk.heart_rate_bpm > 0
        ? chunk.heart_rate_bpm
        : undefined;
    const skipReason =
      typeof chunk.skip_reason === "string" && chunk.skip_reason.trim()
        ? chunk.skip_reason.trim()
        : undefined;

    items.push({
      id: `rt-${chunk.id}`,
      source: "realtime",
      chunkId: chunk.id,
      startSecs,
      endSecs,
      isMapped,
      ...(movement ? { movement } : {}),
      hasContent: Boolean(coachingText || captureAdvice),
      ...(coachingText ? { coachingText } : {}),
      ...(baseCoachingText ? { baseCoachingText } : {}),
      isContextual,
      ...(captureAdvice ? { captureAdvice } : {}),
      ...(captureIssue ? { captureIssue } : {}),
      ...(heartRateBpm != null ? { heartRateBpm } : {}),
      ...(skipReason ? { skipReason } : {}),
    });
  }

  for (let segIdx = 0; segIdx < highlights.length; segIdx++) {
    const seg = highlights[segIdx];
    const movement = normalizeLabel(seg.movement);
    const observations = Array.isArray(seg.observations) ? seg.observations : undefined;

    if (observations && observations.length > 0) {
      for (let obsIdx = 0; obsIdx < observations.length; obsIdx++) {
        const obs = observations[obsIdx];
        const outcome = mapObservationTypeToOutcome(obs.type);
        if (!outcome) continue;
        if (!isValidMediaRange(obs.startSeconds, obs.endSeconds)) continue;
        const observationText =
          typeof obs.reason === "string" && obs.reason.trim()
            ? obs.reason.trim()
            : undefined;
        items.push({
          id: `obs-${segIdx}-${obsIdx}`,
          source: "observed",
          startSecs: obs.startSeconds,
          endSecs: obs.endSeconds,
          isMapped: true,
          ...(movement ? { movement } : {}),
          hasContent: true,
          outcome,
          ...(observationText ? { observationText } : {}),
        });
      }
      continue;
    }

    if (seg.version === 2) continue;

    const outcome = mapLegacyHighlightTypeToOutcome(seg.type);
    if (!outcome) continue;
    if (!isValidMediaRange(seg.startSeconds, seg.endSeconds)) continue;
    const observationText =
      typeof seg.reason === "string" && seg.reason.trim()
        ? seg.reason.trim()
        : undefined;
    items.push({
      id: `obs-${segIdx}`,
      source: "observed",
      startSecs: seg.startSeconds,
      endSecs: seg.endSeconds,
      isMapped: true,
      ...(movement ? { movement } : {}),
      hasContent: true,
      outcome,
      ...(observationText ? { observationText } : {}),
    });
  }

  items.sort(compareItems);
  return items;
}

export function filterVideoFeedbackItems(
  items: VideoFeedbackItem[],
  filter: VideoFeedbackFilter,
  showEmptyRealtime: boolean,
): VideoFeedbackItem[] {
  return items.filter((item) => {
    if (filter === "realtime" && item.source !== "realtime") return false;
    if (filter === "observed" && item.source !== "observed") return false;
    if (item.source === "realtime" && !showEmptyRealtime && !item.hasContent) {
      return false;
    }
    return true;
  });
}

export function findActiveFeedbackIds(
  items: VideoFeedbackItem[],
  currentTime: number,
): Set<string> {
  const active = new Set<string>();
  if (!Number.isFinite(currentTime) || currentTime < 0) return active;
  for (const item of items) {
    if (
      item.isMapped &&
      item.startSecs != null &&
      item.endSecs != null &&
      currentTime >= item.startSecs &&
      currentTime < item.endSecs
    ) {
      active.add(item.id);
    }
  }
  return active;
}

export function formatFeedbackTime(secs: number | null): string {
  if (secs == null || !Number.isFinite(secs) || secs < 0) return "—";
  const wholeSecs = Math.floor(secs);
  const mins = Math.floor(wholeSecs / 60);
  const rem = wholeSecs % 60;
  return `${mins}:${String(rem).padStart(2, "0")}`;
}
