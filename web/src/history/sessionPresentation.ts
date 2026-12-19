import type { AnalysisResult } from "../api/history";
import { legacyOverallSummary } from "./analysisPresentation";
import type { HighlightSegment } from "./highlights";

export function formatSessionShortDate(
  dateStr?: string | null,
  includeTime = false,
): string {
  if (!dateStr) return "";
  const date = new Date(dateStr);
  if (Number.isNaN(date.getTime())) return "";
  const mm = String(date.getMonth() + 1).padStart(2, "0");
  const dd = String(date.getDate()).padStart(2, "0");
  if (!includeTime) return `${mm}/${dd}`;
  const hh = String(date.getHours()).padStart(2, "0");
  const min = String(date.getMinutes()).padStart(2, "0");
  return `${mm}/${dd} ${hh}:${min}`;
}

export function sessionKindLabel(
  sessionId?: string,
  workoutType?: string,
): string {
  const normalizedType = workoutType?.trim().toUpperCase();
  const idMatch = sessionId
    ?.trim()
    .toUpperCase()
    .match(/^(?:P\d+-)?(WARMUP|ACCESSORY|COOLDOWN|WOD)-/);
  const kind =
    normalizedType === "WARMUP" ||
    normalizedType === "ACCESSORY" ||
    normalizedType === "COOLDOWN"
      ? normalizedType
      : idMatch?.[1] ?? normalizedType;

  switch (kind) {
    case "WARMUP":
      return "준비운동";
    case "ACCESSORY":
      return "보조운동";
    case "COOLDOWN":
      return "마무리";
    default:
      return "본운동";
  }
}

export function formatSessionTitle(input: {
  sessionId?: string;
  workoutType?: string;
  wodDescription?: string;
  movementHints?: string[];
  dateStr?: string | null;
}): { title: string; subtitle: string } {
  const kindLabel = sessionKindLabel(input.sessionId, input.workoutType);
  const firstLine = (input.wodDescription ?? "")
    .split(/\r?\n/)
    .map((line) => line.trim())
    .find((line) => line.length > 0);

  let title: string;
  if (firstLine) {
    title =
      firstLine.length > 48 ? `${firstLine.slice(0, 47).trimEnd()}…` : firstLine;
  } else {
    const hints = Array.from(
      new Set(
        (input.movementHints ?? [])
          .map((hint) => hint.trim())
          .filter((hint) => hint.length > 0),
      ),
    ).slice(0, 3);
    title = hints.length > 0 ? hints.join(" · ") : kindLabel;
  }

  const dateLabel = formatSessionShortDate(input.dateStr, true);
  const subtitle = [dateLabel, kindLabel].filter(Boolean).join(" · ");
  return { title, subtitle };
}

export function extractLeadCoaching(
  analysis?: AnalysisResult | null,
): string | null {
  if (!analysis || analysis.status?.toUpperCase() !== "COMPLETED") {
    return null;
  }
  const raw =
    analysis.analysis_summary?.result?.overview ||
    analysis.analysis_summary?.last_success?.overview ||
    legacyOverallSummary(analysis.output);
  if (!raw?.trim()) return null;

  const cleaned = raw
    .replace(/\r\n/g, "\n")
    .split("\n")
    .map((line) => line.replace(/^\s*(?:#{1,6}|[-*+])\s+/, "").trim())
    .filter(Boolean)
    .join(" ")
    .replace(/\*\*|__|`/g, "")
    .replace(/\s+/g, " ")
    .trim();

  if (!cleaned) return null;

  const sentenceMatch = cleaned.match(/^(.+?[.!?])(?:\s|$)/);
  const lead = sentenceMatch ? sentenceMatch[1].trim() : cleaned;
  if (lead.length > 160) {
    return `${lead.slice(0, 159).trimEnd()}…`;
  }
  return lead;
}

export function highlightTypeLabel(type: string): string {
  switch (type) {
    case "best_form":
      return "좋은 동작";
    case "worst_form":
      return "확인할 자세";
    case "mixed_form":
      return "복합 관찰";
    case "fatigue_point":
      return "피로 징후";
    case "key_moment":
      return "주요 장면";
    default:
      return "하이라이트";
  }
}

const HIGHLIGHT_PRIORITY = [
  "worst_form",
  "fatigue_point",
  "best_form",
  "key_moment",
  "mixed_form",
] as const;

export function selectRepresentativeHighlights(
  highlights: HighlightSegment[],
  limit = 2,
): HighlightSegment[] {
  if (limit <= 0 || highlights.length === 0) return [];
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
