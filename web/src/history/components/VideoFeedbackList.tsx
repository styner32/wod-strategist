import { memo, useEffect, useMemo, useRef, useState } from "react";
import {
  buildVideoFeedbackTimeline,
  filterVideoFeedbackItems,
  findActiveFeedbackIds,
  formatFeedbackTime,
  type ObservedOutcome,
  type VideoFeedbackFilter,
  type VideoFeedbackItem,
} from "../../../../shared/videoFeedbackTimeline";
import type { ChunkAnalysisResult } from "../../api/history";
import type { HighlightSegment } from "../highlights";

export interface VideoFeedbackListProps {
  chunks: ChunkAnalysisResult[];
  highlights: HighlightSegment[];
  currentTime: number;
  isOriginal: boolean;
  canSeek: boolean;
  onSeek: (seconds: number) => void;
  onSwitchToOriginal?: () => void;
}

const FILTER_LABELS: Array<{ id: VideoFeedbackFilter; label: string }> = [
  { id: "all", label: "전체" },
  { id: "realtime", label: "실시간" },
  { id: "observed", label: "관찰" },
];

const OUTCOME_STYLE: Record<
  ObservedOutcome,
  { label: string; badgeClass: string; activeClass: string }
> = {
  good: {
    label: "관찰 · 좋음",
    badgeClass: "border-success/40 bg-success/15 text-success",
    activeClass: "border-success/60 bg-success/10",
  },
  needs_work: {
    label: "관찰 · 아쉬움",
    badgeClass: "border-error/40 bg-error/15 text-error",
    activeClass: "border-error/60 bg-error/10",
  },
  fatigue: {
    label: "관찰 · 피로",
    badgeClass: "border-warning/40 bg-warning/15 text-warning",
    activeClass: "border-warning/60 bg-warning/10",
  },
};

function describeItemClasses(item: VideoFeedbackItem, isActive: boolean): string {
  if (isActive) {
    if (item.source === "observed" && item.outcome) {
      return OUTCOME_STYLE[item.outcome].activeClass;
    }
    return "border-accent/60 bg-accent/10";
  }
  return "border-border/60 bg-bg-secondary/60 hover:bg-bg-tertiary/60";
}

export const VideoFeedbackList = memo(function VideoFeedbackList({
  chunks,
  highlights,
  currentTime,
  isOriginal,
  canSeek,
  onSeek,
  onSwitchToOriginal,
}: VideoFeedbackListProps) {
  const [expanded, setExpanded] = useState(true);
  const [filter, setFilter] = useState<VideoFeedbackFilter>("all");
  const [showEmptyRealtime, setShowEmptyRealtime] = useState(false);
  const [autoFollow, setAutoFollow] = useState(true);

  const listRef = useRef<HTMLOListElement | null>(null);
  const itemRefs = useRef<Map<string, HTMLLIElement>>(new Map());

  const allItems = useMemo(
    () => buildVideoFeedbackTimeline(chunks, highlights, "ko"),
    [chunks, highlights],
  );
  const realtimeWithContentCount = useMemo(
    () => allItems.filter((item) => item.source === "realtime" && item.hasContent).length,
    [allItems],
  );
  const realtimeTotalCount = useMemo(
    () => allItems.filter((item) => item.source === "realtime").length,
    [allItems],
  );
  const observedCount = useMemo(
    () => allItems.filter((item) => item.source === "observed").length,
    [allItems],
  );

  const filteredItems = useMemo(
    () => filterVideoFeedbackItems(allItems, filter, showEmptyRealtime),
    [allItems, filter, showEmptyRealtime],
  );
  const activeIds = useMemo(
    () => findActiveFeedbackIds(filteredItems, currentTime),
    [filteredItems, currentTime],
  );
  const firstActiveId = useMemo(
    () => filteredItems.find((item) => activeIds.has(item.id))?.id,
    [filteredItems, activeIds],
  );

  // Scroll only inside the list container; never call scrollIntoView() on the page.
  useEffect(() => {
    if (!expanded || !autoFollow || !firstActiveId) return;
    if (typeof window === "undefined") return;
    const container = listRef.current;
    const activeEl = itemRefs.current.get(firstActiveId);
    if (!container || !activeEl) return;
    if (
      typeof container.getBoundingClientRect !== "function" ||
      typeof activeEl.getBoundingClientRect !== "function"
    ) {
      return;
    }
    const containerRect = container.getBoundingClientRect();
    const activeRect = activeEl.getBoundingClientRect();
    if (activeRect.top < containerRect.top) {
      container.scrollTop -= containerRect.top - activeRect.top;
    } else if (activeRect.bottom > containerRect.bottom) {
      container.scrollTop += activeRect.bottom - containerRect.bottom;
    }
  }, [autoFollow, expanded, firstActiveId]);

  if (allItems.length === 0) return null;

  const canRowSeekBase = canSeek && isOriginal;
  const activeCount = activeIds.size;

  return (
    <section
      data-testid="video-feedback-list"
      aria-label="실시간 피드백 및 관찰 리스트"
      className="rounded-xl border border-border bg-bg-elevated p-3 space-y-2.5"
    >
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="min-w-0 flex flex-wrap items-center gap-2">
          <h2 className="text-sm font-semibold text-text-primary">
            실시간 피드백 · 관찰
          </h2>
          <span className="rounded-md bg-bg-tertiary px-2 py-0.5 text-xs font-medium text-text-secondary">
            실시간 {realtimeWithContentCount}/{realtimeTotalCount} · 관찰 {observedCount}
          </span>
        </div>
        <button
          type="button"
          aria-expanded={expanded}
          onClick={() => setExpanded((prev) => !prev)}
          className="min-h-8 rounded-md border border-border px-2.5 py-1 text-xs font-medium text-text-secondary hover:bg-bg-tertiary hover:text-text-primary"
        >
          {expanded ? "접기" : "펼치기"}
        </button>
      </div>

      {expanded && (
        <>
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div className="flex flex-wrap items-center gap-1" role="group" aria-label="항목 필터">
              {FILTER_LABELS.map((option) => {
                const selected = filter === option.id;
                return (
                  <button
                    key={option.id}
                    type="button"
                    aria-pressed={selected}
                    onClick={() => setFilter(option.id)}
                    className={`min-h-8 rounded-md border px-2.5 py-1 text-xs font-medium transition-colors ${
                      selected
                        ? "border-accent/50 bg-accent/15 text-accent"
                        : "border-border bg-bg-secondary text-text-secondary hover:bg-bg-tertiary hover:text-text-primary"
                    }`}
                  >
                    {option.label}
                  </button>
                );
              })}
            </div>

            <div className="flex flex-wrap items-center gap-2">
              {filter !== "observed" && (
                <label className="inline-flex cursor-pointer items-center gap-1.5 text-xs text-text-secondary">
                  <input
                    type="checkbox"
                    checked={showEmptyRealtime}
                    onChange={(event) => setShowEmptyRealtime(event.target.checked)}
                    className="h-3.5 w-3.5 accent-accent"
                  />
                  빈 구간 포함
                </label>
              )}
              <button
                type="button"
                aria-pressed={autoFollow}
                onClick={() => setAutoFollow((prev) => !prev)}
                className={`min-h-8 rounded-md border px-2.5 py-1 text-xs font-medium transition-colors ${
                  autoFollow
                    ? "border-accent/40 bg-accent/10 text-accent"
                    : "border-border bg-bg-secondary text-text-secondary hover:bg-bg-tertiary"
                }`}
              >
                따라가기
              </button>
            </div>
          </div>

          {canSeek && !isOriginal && (
            <div className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-warning/30 bg-warning/10 px-3 py-2 text-xs text-warning">
              <span>원본(Original) 영상에서 항목 위치로 정확히 이동할 수 있습니다.</span>
              {onSwitchToOriginal && (
                <button
                  type="button"
                  onClick={onSwitchToOriginal}
                  className="min-h-8 rounded border border-warning/40 bg-warning/15 px-2.5 py-1 font-medium text-warning hover:bg-warning/25"
                >
                  원본 영상으로 전환
                </button>
              )}
            </div>
          )}

          {activeCount === 0 && filteredItems.length > 0 && (
            <p className="rounded-lg border border-border/60 bg-bg-secondary/40 px-2.5 py-1.5 text-xs text-text-muted">
              현재 구간에 표시할 실시간 피드백·관찰이 없습니다.
            </p>
          )}

          {filteredItems.length === 0 ? (
            <p className="rounded-lg border border-border/60 bg-bg-secondary/40 px-3 py-4 text-center text-xs text-text-muted">
              표시할 항목이 없습니다.
            </p>
          ) : (
            <ol
              ref={listRef}
              className="max-h-56 lg:max-h-[26vh] space-y-1.5 overflow-y-auto pr-1"
              style={{ scrollbarWidth: "thin", scrollbarColor: "#3f3f46 transparent" }}
            >
              {filteredItems.map((item) => {
                const isActive = activeIds.has(item.id);
                const rowCanSeek = canRowSeekBase && item.isMapped && item.startSecs != null;
                const timeLabel = item.isMapped
                  ? `${formatFeedbackTime(item.startSecs)}–${formatFeedbackTime(item.endSecs)}`
                  : "시간 미확인";
                const outcomeMeta =
                  item.source === "observed" && item.outcome
                    ? OUTCOME_STYLE[item.outcome]
                    : undefined;

                return (
                  <li
                    key={item.id}
                    ref={(node) => {
                      if (node) {
                        itemRefs.current.set(item.id, node);
                      } else {
                        itemRefs.current.delete(item.id);
                      }
                    }}
                    data-active={isActive ? "true" : "false"}
                    data-source={item.source}
                    className={`rounded-lg border transition-colors ${describeItemClasses(item, isActive)}`}
                  >
                    <button
                      type="button"
                      disabled={!rowCanSeek}
                      onClick={() => {
                        if (rowCanSeek && item.startSecs != null) onSeek(item.startSecs);
                      }}
                      className={`w-full rounded-lg p-2.5 text-left focus-visible:outline-2 focus-visible:outline-accent ${
                        rowCanSeek ? "cursor-pointer" : "cursor-not-allowed opacity-80"
                      }`}
                    >
                      <div className="flex flex-wrap items-center gap-1.5">
                        <span className="font-mono text-xs font-semibold text-text-primary tabular-nums">
                          {timeLabel}
                        </span>
                        {item.source === "realtime" ? (
                          <span className="rounded border border-accent/40 bg-accent/15 px-1.5 py-0.5 text-xs font-medium text-accent">
                            실시간
                          </span>
                        ) : outcomeMeta ? (
                          <span
                            className={`rounded border px-1.5 py-0.5 text-xs font-medium ${outcomeMeta.badgeClass}`}
                          >
                            {outcomeMeta.label}
                          </span>
                        ) : null}
                        {item.source === "realtime" && item.isContextual && (
                          <span className="rounded border border-border bg-bg-tertiary px-1.5 py-0.5 text-xs text-text-secondary">
                            연결 코칭
                          </span>
                        )}
                        {item.movement && (
                          <span className="rounded bg-bg-tertiary px-1.5 py-0.5 text-xs font-medium text-text-primary">
                            {item.movement}
                          </span>
                        )}
                        {item.source === "realtime" && item.heartRateBpm != null && (
                          <span className="rounded bg-bg-tertiary px-1.5 py-0.5 font-mono text-xs text-text-secondary tabular-nums">
                            ♥ {item.heartRateBpm}
                          </span>
                        )}
                      </div>

                      {item.source === "realtime" ? (
                        <div className="mt-1.5 space-y-1">
                          {item.coachingText ? (
                            <p className="whitespace-pre-wrap break-words text-xs leading-relaxed text-text-primary">
                              {item.coachingText}
                            </p>
                          ) : (
                            <p className="text-xs text-text-muted">실시간 피드백 없음</p>
                          )}
                          {item.captureAdvice && (
                            <p className="rounded border border-warning/30 bg-warning/10 px-2 py-1 text-xs text-warning">
                              촬영: {item.captureAdvice}
                            </p>
                          )}
                        </div>
                      ) : item.observationText ? (
                        <p className="mt-1.5 whitespace-pre-wrap break-words text-xs leading-relaxed text-text-primary">
                          {item.observationText}
                        </p>
                      ) : null}
                    </button>
                  </li>
                );
              })}
            </ol>
          )}
        </>
      )}
    </section>
  );
});
