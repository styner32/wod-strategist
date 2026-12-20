import { withoutWorkoutEvidence } from "../../shared/analysisEvidence";
import type { AnalysisResult } from "./history";
import { parseHighlightSegments, type HighlightSegment } from "./highlights";
import { formatSessionLabel } from "./sessionLabel";

const GENERIC_WORKOUT_TYPES = new Set([
  "WOD",
  "WARMUP",
  "ACCESSORY",
  "COOLDOWN",
  "CROSSFIT",
  "WEIGHT_TRAINING",
  "SURFING",
  "YOGA",
]);

const HIGHLIGHT_PRIORITY = [
  "worst_form",
  "fatigue_point",
  "best_form",
  "key_moment",
  "mixed_form",
] as const;

function parseOutputJSON(output?: string): {
  summary?: string;
  workoutType?: string;
} {
  if (!output) return {};
  try {
    const parsed = JSON.parse(output);
    if (!parsed || typeof parsed !== "object") return {};
    return {
      summary:
        typeof parsed.overall_summary === "string"
          ? parsed.overall_summary
          : typeof parsed.summary === "string"
            ? parsed.summary
            : undefined,
      workoutType:
        typeof parsed.workout_type === "string"
          ? parsed.workout_type
          : undefined,
    };
  } catch {
    return {};
  }
}

export function resolveHistoryTitle(
  item: Pick<AnalysisResult, "session_id" | "wod_description" | "output">,
): string {
  const firstLine = (item.wod_description ?? "")
    .split(/\r?\n/)
    .map((line) => line.trim())
    .find((line) => line.length > 0);
  if (firstLine) {
    return firstLine.length > 48
      ? `${firstLine.slice(0, 47).trimEnd()}…`
      : firstLine;
  }

  const parsed = parseOutputJSON(item.output);
  const candidateType = parsed.workoutType?.trim();
  if (
    candidateType &&
    !GENERIC_WORKOUT_TYPES.has(candidateType.toUpperCase())
  ) {
    return candidateType.length > 48
      ? `${candidateType.slice(0, 47).trimEnd()}…`
      : candidateType;
  }

  return formatSessionLabel(item.session_id);
}

function cleanCoachingText(raw: string): string | null {
  const stripped = withoutWorkoutEvidence(raw)
    .replace(/```[\s\S]*?```/g, "")
    .replace(/\r\n/g, "\n")
    .split("\n")
    .map((line) => line.replace(/^\s*(?:#{1,6}|[-*+]|\d+\.)\s+/, "").trim())
    .filter((line) => line.length > 0 && !/^---+$/.test(line))
    .join(" ")
    .replace(/\*\*|__|`/g, "")
    .replace(/\s+/g, " ")
    .trim();

  if (!stripped) return null;

  const sentenceMatch = stripped.match(/^(.+?[.!?])(?:\s|$)/);
  const lead = sentenceMatch ? sentenceMatch[1].trim() : stripped;
  return lead.length > 150 ? `${lead.slice(0, 149).trimEnd()}…` : lead;
}

export function extractMobileLeadCoaching(
  item: Pick<AnalysisResult, "status" | "output" | "analysis_summary">,
): string | null {
  if (item.status?.toUpperCase() !== "COMPLETED") {
    return null;
  }

  const overview =
    item.analysis_summary?.result?.overview ||
    item.analysis_summary?.last_success?.overview;
  if (overview?.trim()) {
    return cleanCoachingText(overview);
  }

  const parsed = parseOutputJSON(item.output);
  if (parsed.summary?.trim()) {
    return cleanCoachingText(parsed.summary);
  }

  if (item.output?.trim()) {
    // Skip raw JSON outputs that lack summary fields.
    if (item.output.trim().startsWith("{")) return null;
    return cleanCoachingText(item.output);
  }

  return null;
}

export function selectMobileRepresentativeHighlights(
  raw: unknown,
  limit = 2,
): HighlightSegment[] {
  if (limit <= 0) return [];
  const highlights = parseHighlightSegments(raw);
  if (highlights.length === 0) return [];

  const selected: HighlightSegment[] = [];
  const seenStart = new Set<number>();

  for (const type of HIGHLIGHT_PRIORITY) {
    if (selected.length >= limit) break;
    const match = highlights.find(
      (h) => h.type === type && !seenStart.has(h.startSeconds),
    );
    if (match) {
      selected.push(match);
      seenStart.add(match.startSeconds);
    }
  }

  for (const h of highlights) {
    if (selected.length >= limit) break;
    if (!seenStart.has(h.startSeconds)) {
      selected.push(h);
      seenStart.add(h.startSeconds);
    }
  }

  return selected;
}

export interface SectionKindCounts {
  main: number;
  warmup: number;
  accessory: number;
  cooldown: number;
}

export function countSectionKinds(
  items: Pick<AnalysisResult, "session_id" | "workout_type">[],
): SectionKindCounts {
  const counts: SectionKindCounts = {
    main: 0,
    warmup: 0,
    accessory: 0,
    cooldown: 0,
  };

  for (const item of items) {
    const normalizedType = item.workout_type?.trim().toUpperCase();
    const idMatch = item.session_id
      ?.trim()
      .toUpperCase()
      .match(/^(?:P\d+-)?(WARMUP|ACCESSORY|COOLDOWN|WOD)-/);
    const kind =
      normalizedType === "WARMUP" ||
      normalizedType === "ACCESSORY" ||
      normalizedType === "COOLDOWN"
        ? normalizedType
        : idMatch?.[1] ?? normalizedType;

    if (kind === "WARMUP") counts.warmup += 1;
    else if (kind === "ACCESSORY") counts.accessory += 1;
    else if (kind === "COOLDOWN") counts.cooldown += 1;
    else counts.main += 1;
  }

  return counts;
}
