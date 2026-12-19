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

const KOREAN_WEEKDAYS = ["일", "월", "화", "수", "목", "금", "토"] as const;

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

export function extractReadableWorkoutHint(workoutType?: string): string | undefined {
  const trimmed = workoutType?.trim();
  if (!trimmed) return undefined;
  if (GENERIC_WORKOUT_TYPES.has(trimmed.toUpperCase())) return undefined;
  return trimmed;
}

export function formatHistoryTime(dateStr?: string | null): string {
  if (!dateStr) return "";
  const date = new Date(dateStr);
  if (Number.isNaN(date.getTime())) return "";
  const hh = String(date.getHours()).padStart(2, "0");
  const min = String(date.getMinutes()).padStart(2, "0");
  return `${hh}:${min}`;
}

export function formatHistoryDateGroupLabel(
  dateStr?: string | null,
  now: Date = new Date(),
): { key: string; label: string } {
  if (!dateStr) return { key: "unknown", label: "날짜 미상" };
  const date = new Date(dateStr);
  if (Number.isNaN(date.getTime())) {
    return { key: "unknown", label: "날짜 미상" };
  }
  const year = date.getFullYear();
  const month = date.getMonth() + 1;
  const day = date.getDate();
  const key = `${year}-${String(month).padStart(2, "0")}-${String(day).padStart(2, "0")}`;
  const weekday = KOREAN_WEEKDAYS[date.getDay()];
  const label =
    year === now.getFullYear()
      ? `${month}월 ${day}일 (${weekday})`
      : `${year}년 ${month}월 ${day}일 (${weekday})`;
  return { key, label };
}

export interface DateGroupCounts {
  main: number;
  warmup: number;
  accessory: number;
  cooldown: number;
}

export interface HistoryDateGroup<T> {
  key: string;
  label: string;
  items: T[];
  counts: DateGroupCounts;
}

export function groupHistoryByDate<
  T extends Pick<AnalysisResult, "session_id" | "workout_type" | "workout_at" | "created_at">,
>(items: T[], now: Date = new Date()): HistoryDateGroup<T>[] {
  const groups: HistoryDateGroup<T>[] = [];
  const byKey = new Map<string, HistoryDateGroup<T>>();

  for (const item of items) {
    const { key, label } = formatHistoryDateGroupLabel(
      item.workout_at || item.created_at,
      now,
    );
    let group = byKey.get(key);
    if (!group) {
      group = {
        key,
        label,
        items: [],
        counts: { main: 0, warmup: 0, accessory: 0, cooldown: 0 },
      };
      byKey.set(key, group);
      groups.push(group);
    }
    group.items.push(item);
    const kind = sessionKindLabel(item.session_id, item.workout_type);
    if (kind === "준비운동") group.counts.warmup += 1;
    else if (kind === "보조운동") group.counts.accessory += 1;
    else if (kind === "마무리") group.counts.cooldown += 1;
    else group.counts.main += 1;
  }

  return groups;
}

export function formatDateGroupSummary(counts: DateGroupCounts): string {
  const parts: string[] = [];
  if (counts.main > 0) parts.push(`본운동 ${counts.main}건`);
  if (counts.warmup > 0) parts.push(`준비운동 ${counts.warmup}건`);
  if (counts.accessory > 0) parts.push(`보조운동 ${counts.accessory}건`);
  if (counts.cooldown > 0) parts.push(`마무리 ${counts.cooldown}건`);
  return parts.join(" · ");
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
