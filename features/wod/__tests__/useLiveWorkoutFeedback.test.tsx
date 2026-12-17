import { act, renderHook } from "@testing-library/react-native";
import { useLocale } from "../../i18n";
import { fetchActivitySummary, fetchChunkAnalysis, type ChunkAnalysisResult } from "../api";
import { useLiveWorkoutFeedback } from "../useLiveWorkoutFeedback";
import type { ActivitySummary } from "../../../shared/activity";

jest.mock("../api", () => ({ fetchActivitySummary: jest.fn(), fetchChunkAnalysis: jest.fn() }));
jest.mock("../../i18n", () => ({ useLocale: jest.fn() }));

function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>(done => { resolve = done; });
  return { promise, resolve };
}
const row = (session: string): ChunkAnalysisResult => ({
  id: 1, session_id: session, status: "COMPLETED", output: "Basic cue", start_secs: 0, end_secs: 10,
  created_at: "2026-09-16T00:00:00Z", updated_at: "2026-09-16T00:00:00Z",
  capture_assessment: { state: "needs_adjustment", advice: { ko: "발끝까지", en: "Include feet" } },
});
const summary = (count: number, state: ActivitySummary["review_state"] = "provisional"): ActivitySummary => ({
  version: 1, available: true, source_version: "v1", review_version: 1, review_state: state,
  coverage_scope: "recorded_chunks", movements: [{ movement: "Air Squat", unit: "reps", count, seconds: 0 }], unassessed: [], reviews: [],
});

describe("live feedback polling", () => {
  beforeEach(() => {
    jest.useFakeTimers();
    jest.setSystemTime(10000);
    jest.resetAllMocks();
    jest.mocked(useLocale).mockReturnValue("en");
  });
  afterEach(() => { jest.useRealTimers(); });
  it("fills earlier gaps, preserves the list on network errors and updates a cue in place", async () => {
    const first = row("s");
    const second = { ...first, id: 2, start_secs: 10, end_secs: 20 };
    const third = { ...first, id: 3, start_secs: 20, end_secs: 30 };
    const updated = {
      ...first,
      contextual_coaching: { current_chunk_id: 1, source_chunk_ids: [], sources: [], text: { ko: "연결 코칭", en: "Connected cue" } },
    };
    jest.mocked(fetchChunkAnalysis)
      .mockResolvedValueOnce([third])
      .mockResolvedValueOnce([second, first, third])
      .mockRejectedValueOnce(new Error("offline"))
      .mockResolvedValueOnce([updated, second, third]);
    jest.mocked(fetchActivitySummary).mockResolvedValue(summary(1));
    const session = { current: "s" }, start = { current: 0 };
    const { result, rerender } = renderHook(() => useLiveWorkoutFeedback(true, 1, session, start));
    await act(async () => { await Promise.resolve(); });
    expect(result.current.feedbackItems.map(item => item.id)).toEqual([3]);
    await act(async () => { jest.advanceTimersByTime(3000); });
    const items = result.current.feedbackItems;
    expect(items.map(item => item.id)).toEqual([3, 2, 1]);
    await act(async () => { jest.advanceTimersByTime(3000); });
    expect(result.current.feedbackItems).toBe(items);
    await act(async () => { jest.advanceTimersByTime(3000); });
    expect(result.current.feedbackItems.map(item => item.text)).toEqual(["Basic cue", "Basic cue", "Connected cue"]);
    jest.mocked(useLocale).mockReturnValue("ko");
    rerender({});
    expect(result.current.feedbackItems[2].text).toBe("연결 코칭");
    expect(fetchChunkAnalysis).toHaveBeenCalledTimes(4);
  });
  it.each([
    { sessionId: "next", profileId: 1, recording: true },
    { sessionId: "s", profileId: 2, recording: true },
    { sessionId: "s", profileId: 1, recording: false },
  ])("clears visible cues for $sessionId, profile $profileId, recording $recording", async next => {
    jest.mocked(fetchChunkAnalysis).mockResolvedValueOnce([row("s")]).mockReturnValue(deferred<ChunkAnalysisResult[]>().promise);
    jest.mocked(fetchActivitySummary).mockResolvedValueOnce(summary(1)).mockReturnValue(deferred<ActivitySummary>().promise);
    const session = { current: "s" }, start = { current: 0 };
    const { result, rerender } = renderHook(({ recording, profileId }: typeof next) =>
      useLiveWorkoutFeedback(recording, profileId, session, start), { initialProps: { recording: true, profileId: 1, sessionId: "s" } });
    await act(async () => { await Promise.resolve(); });
    expect(result.current.feedbackItems).toHaveLength(1);
    expect(result.current.summary).not.toBeNull();
    session.current = next.sessionId;
    await act(async () => { rerender(next); });
    expect(result.current.feedbackItems).toEqual([]);
    expect(result.current.captureAdvice).toBeNull();
    expect(result.current.coaching).toBeNull();
    expect(result.current.summary).toBeNull();
  });
  it("delivers camera guidance without waiting for a slow aggregate response", async () => {
    const pending = deferred<ActivitySummary>();
    jest.mocked(fetchChunkAnalysis).mockResolvedValue([row("s")]);
    jest.mocked(fetchActivitySummary).mockReturnValue(pending.promise);
    const session = { current: "s" }, start = { current: 0 };
    const { result, unmount } = renderHook(() => useLiveWorkoutFeedback(true, 1, session, start));
    await act(async () => { await Promise.resolve(); });
    expect(result.current.captureAdvice).toBe("Include feet");
    expect(result.current.coaching).toBe("Basic cue");
    expect(result.current.summary).toBeNull();
    unmount();
  });
  it("ignores old-session results and replaces a provisional total with the reviewed total", async () => {
    const oldChunks = deferred<ChunkAnalysisResult[]>(), oldSummary = deferred<ActivitySummary>();
    jest.mocked(fetchChunkAnalysis).mockReturnValueOnce(oldChunks.promise).mockResolvedValue([row("new")]);
    jest.mocked(fetchActivitySummary).mockReturnValueOnce(oldSummary.promise).mockResolvedValueOnce(summary(1)).mockResolvedValue(summary(2, "completed"));
    const session = { current: "old" }, start = { current: 0 };
    const { result, rerender, unmount } = renderHook(() => useLiveWorkoutFeedback(true, 1, session, start));
    session.current = "new"; rerender({});
    await act(async () => { oldChunks.resolve([row("old")]); oldSummary.resolve(summary(999)); await Promise.resolve(); });
    expect(result.current.summary).toBeNull();
    expect(result.current.coaching).toBeNull();
    expect(result.current.feedbackItems).toEqual([]);
    await act(async () => { jest.advanceTimersByTime(3000); await Promise.resolve(); });
    expect(result.current.summary?.movements[0].count).toBe(1);
    await act(async () => { jest.advanceTimersByTime(3000); await Promise.resolve(); });
    expect(result.current.summary?.movements[0].count).toBe(2);
    expect(result.current.summary?.review_state).toBe("completed");
    unmount();
  });
  it("clears display and aborts in-flight requests when recording stops", async () => {
    const pending = deferred<ChunkAnalysisResult[]>();
    jest.mocked(fetchChunkAnalysis).mockReturnValue(pending.promise);
    jest.mocked(fetchActivitySummary).mockResolvedValue(summary(1));
    const session = { current: "s" }, start = { current: 0 };
    const { result, rerender } = renderHook(({ recording }: { recording: boolean }) => useLiveWorkoutFeedback(recording, 1, session, start), { initialProps: { recording: true } });
    await act(async () => { await Promise.resolve(); });
    const signal = jest.mocked(fetchChunkAnalysis).mock.calls[0][1];
    rerender({ recording: false });
    expect(signal?.aborted).toBe(true);
    await act(async () => { pending.resolve([row("s")]); await Promise.resolve(); });
    expect(result.current.summary).toBeNull(); expect(result.current.captureAdvice).toBeNull();
    expect(result.current.feedbackItems).toEqual([]);
  });
});
