import type { ChunkAnalysisResult } from "./api";

export interface LiveFeedbackItem {
  id: number;
  startSecs: number;
  endSecs: number;
  text: string;
  exerciseType?: string;
}

type TimedChunk = ChunkAnalysisResult & { start_secs: number; end_secs: number };

function isCapture(row: ChunkAnalysisResult, sessionId: string): row is TimedChunk {
  return row.session_id === sessionId &&
    Number.isFinite(row.start_secs) && Number.isFinite(row.end_secs) &&
    row.start_secs! >= 0 && row.end_secs! > row.start_secs!;
}

function newestCaptureFirst(a: TimedChunk, b: TimedChunk): number {
  return b.end_secs - a.end_secs || b.start_secs - a.start_secs ||
    Number(b.status === "COMPLETED") - Number(a.status === "COMPLETED") || a.id - b.id;
}

export function latestCaptureResult(
  previous: ChunkAnalysisResult | null,
  rows: ChunkAnalysisResult[],
  sessionId: string,
): ChunkAnalysisResult | null {
  let candidate: TimedChunk | undefined;
  for (const row of rows) {
    if (isCapture(row, sessionId) && (!candidate || newestCaptureFirst(row, candidate) < 0)) candidate = row;
  }
  if (previous?.session_id !== sessionId) previous = null;
  if (!candidate) return previous;
  if (previous && candidate.end_secs! < previous.end_secs!) return previous;
  if (previous?.id === candidate.id && Date.parse(candidate.updated_at) < Date.parse(previous.updated_at)) return previous;
  return candidate;
}

// Capture offsets include pauses. These ranges are for the recording screen only.
export function liveFeedbackItems(rows: ChunkAnalysisResult[], sessionId: string, locale: string): LiveFeedbackItem[] {
  const byId = new Map<number, TimedChunk>();
  for (const row of rows) {
    if (!isCapture(row, sessionId) || row.status !== "COMPLETED") continue;
    const previous = byId.get(row.id);
    if (previous && Date.parse(previous.updated_at) > Date.parse(row.updated_at)) continue;
    byId.set(row.id, row);
  }
  const items: LiveFeedbackItem[] = [];
  for (const row of [...byId.values()].sort(newestCaptureFirst)) {
    const text = coachingText(row, locale)?.trim();
    if (!text || text === "[NO_EXERCISE]") continue;
    items.push({ id: row.id, startSecs: row.start_secs, endSecs: row.end_secs, text, exerciseType: row.exercise_type });
  }
  return items;
}

export function captureAdviceAt(chunk: ChunkAnalysisResult | null, elapsedSeconds: number, locale: string): string | null {
  if (!chunk || chunk.status !== "COMPLETED" || !Number.isFinite(chunk.end_secs)) return null;
  const age = elapsedSeconds - chunk.end_secs!;
  if (age < 0 || age > 30 || chunk.capture_assessment?.state !== "needs_adjustment") return null;
  return (locale === "ko" ? chunk.capture_assessment.advice.ko : chunk.capture_assessment.advice.en) || null;
}

export function coachingText(chunk: ChunkAnalysisResult | null, locale: string): string | null {
  if (!chunk || chunk.status !== "COMPLETED") return null;
  // Recent same-movement coaching is validated after observation on the server;
  // select the separate result without changing the independent chunk output.
  const contextual = chunk.contextual_coaching;
  if (contextual?.current_chunk_id === chunk.id) {
    const text = locale === "ko" ? contextual.text?.ko : contextual.text?.en;
    if (typeof text === "string" && text.trim()) return text;
  }
  return chunk.output || null;
}
