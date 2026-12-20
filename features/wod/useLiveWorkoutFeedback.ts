import { useEffect, useMemo, useState, type RefObject } from "react";
import { useLocale } from "../i18n";
import { fetchActivitySummary, fetchChunkAnalysis, type ChunkAnalysisResult } from "./api";
import type { ActivitySummary } from "../../shared/activity";
import { captureAdviceAt, coachingText, latestCaptureResult, liveFeedbackItems, type LiveFeedbackItem } from "./liveFeedback";

interface ChunkSnapshot {
  sessionId: string;
  profileId: number;
  latest: ChunkAnalysisResult | null;
  rows: ChunkAnalysisResult[];
}

const EMPTY_FEEDBACK: LiveFeedbackItem[] = [];

export function useLiveWorkoutFeedback(recording: boolean, profileId: number, session: RefObject<string>, startedAt: RefObject<number>) {
  const locale = useLocale();
  const [result, setResult] = useState<ChunkSnapshot | null>(null);
  const [summary, setSummary] = useState<{ sessionId: string; profileId: number; value: ActivitySummary } | null>(null);
  const [now, setNow] = useState(Date.now);
  const current = recording && result?.sessionId === session.current && result.profileId === profileId ? result : null;
  const currentSummary = recording && summary?.sessionId === session.current && summary.profileId === profileId ? summary : null;
  if (result && !current) setResult(null);
  if (summary && !currentSummary) setSummary(null);

  useEffect(() => {
    if (!recording || !profileId) return;
    let active = true, busy = false;
    let request: AbortController | undefined;
    const poll = async () => {
      if (busy) return;
      const sid = session.current;
      if (!sid) return;
      busy = true;
      const controller = new AbortController();
      request = controller;
      const timeout = setTimeout(() => controller.abort(), 10000);
      const isCurrent = () => active && !controller.signal.aborted && sid === session.current;
      try {
        await Promise.allSettled([
          fetchChunkAnalysis(sid, controller.signal).then(chunks => {
            if (!isCurrent() || !Array.isArray(chunks)) return;
            setResult(old => ({
              sessionId: sid, profileId, rows: chunks,
              latest: latestCaptureResult(old?.latest ?? null, chunks, sid),
            }));
          }),
          fetchActivitySummary(sid, profileId, controller.signal).then(value => {
            if (isCurrent()) setSummary({ sessionId: sid, profileId, value });
          }),
        ]);
      } finally { clearTimeout(timeout); busy = false; }
    };
    void poll();
    const pollTimer = setInterval(() => void poll(), 3000);
    const clockTimer = setInterval(() => setNow(Date.now()), 1000);
    return () => { active = false; request?.abort(); clearInterval(pollTimer); clearInterval(clockTimer); };
  }, [recording, profileId, session, startedAt]);
  const feedbackItems = useMemo(() => {
    if (!current) return EMPTY_FEEDBACK;
    const items = liveFeedbackItems(current.rows, current.sessionId, locale);
    return items.length ? items : EMPTY_FEEDBACK;
  }, [current, locale]);
  return {
    sessionId: current?.sessionId,
    feedbackItems,
    captureAdvice: captureAdviceAt(current?.latest ?? null, (now - startedAt.current) / 1000, locale),
    coaching: coachingText(current?.latest ?? null, locale),
    summary: currentSummary?.value ?? null,
  };
}
