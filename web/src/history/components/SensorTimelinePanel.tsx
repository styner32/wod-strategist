import { memo, useCallback, useId, useMemo, useRef, useState } from "react";
import type { SensorTimelineResponse } from "../../api/history";
import {
  compareH10MemoryWithTimeline,
  h10MemoryToRenderableSamples,
  h10MemoryValueAtTime,
  parseH10MemoryData,
} from "../h10MemoryRecord";
import {
  buildSvgLinePath,
  captureToMedia,
  decimatePoints,
  formatTimelineTime,
  mediaToCapture,
  timelineValueAtTime,
} from "../timelineUtils";
import ko from "../../../../features/i18n/locales/ko.json";

const labels = ko.sensorTimeline;

export interface SensorTimelinePanelProps {
  timelineResponse?: SensorTimelineResponse | null;
  isLoading?: boolean;
  currentTime?: number;
  onSeekMedia?: (mediaSec: number) => void;
  isMergedVideo?: boolean;
  onReprocess?: () => Promise<void> | void;
  isReprocessing?: boolean;
  reprocessError?: string;
  onRefreshStatus?: () => void;
  sessionId?: string;
  profileId?: number;
  h10MemoryData?: unknown;
}

function getStatusLabel(status?: string): string {
  if (!status) return labels.noData;
  switch (status) {
    case "paused":
      return labels.paused;
    case "invalid":
    case "unstable":
      return labels.invalid;
    case "gap":
    case "missing":
      return labels.gap;
    default:
      return labels.noData;
  }
}

export const SensorTimelinePanel = memo(function SensorTimelinePanel({
  timelineResponse,
  isLoading,
  currentTime,
  onSeekMedia,
  isMergedVideo = true,
  onReprocess,
  isReprocessing,
  reprocessError,
  onRefreshStatus,
  h10MemoryData,
}: SensorTimelinePanelProps) {
  const svgRef = useRef<SVGSVGElement | null>(null);
  const [zoomRange, setZoomRange] = useState<[number, number] | null>(null);
  const [hoverMs, setHoverMs] = useState<number | null>(null);
  const [dragState, setDragState] = useState<{ startMs: number; currentMs: number } | null>(null);
  const [showH10Memory, setShowH10Memory] = useState(true);
  const [metricView, setMetricView] = useState<"both" | "hr" | "acc">("both");
  const filterId = useId();

  const showHr = metricView === "both" || metricView === "hr";
  const showAcc = metricView === "both" || metricView === "acc";

  const parsedH10 = useMemo(
    () => (h10MemoryData ? parseH10MemoryData(h10MemoryData) : null),
    [h10MemoryData],
  );

  const timeline = timelineResponse?.timeline;
  const segments = timelineResponse?.video_mapping?.segments ?? [];

  const points = useMemo(() => timeline?.points ?? [], [timeline]);

  const timelineStartMs = 0;
  const timelineEndMs = Math.max(0, timeline?.duration_ms ?? 0);
  const activeStartMs = zoomRange ? zoomRange[0] : timelineStartMs;
  const activeEndMs = zoomRange ? zoomRange[1] : timelineEndMs;
  const activeDurationMs = Math.max(1, activeEndMs - activeStartMs);

  // SVG dimensions
  const svgWidth = 800;
  const svgHeight = metricView === "both" ? 290 : 230;
  const margin = { top: 20, right: 30, bottom: 25, left: 55 };
  const chartWidth = svgWidth - margin.left - margin.right;

  const topChartY = margin.top;
  const topChartH = metricView === "both" ? 100 : 170;

  const botChartY = metricView === "both" ? 150 : margin.top;
  const botChartH = metricView === "both" ? 100 : 170;
  const contentTopY = topChartY;
  const contentBottomY = metricView === "hr" ? topChartY + topChartH : botChartY + botChartH;

  // Comparison summary
  const comparison = useMemo(
    () => (parsedH10 ? compareH10MemoryWithTimeline(parsedH10, timeline) : null),
    [parsedH10, timeline],
  );

  // Downsampled points and paths
  const h10Samples = useMemo(
    () =>
      parsedH10
        ? h10MemoryToRenderableSamples(parsedH10, activeStartMs, activeEndMs, chartWidth)
        : [],
    [parsedH10, activeStartMs, activeEndMs, chartWidth],
  );

  // X scale helpers
  const xScale = useCallback(
    (ms: number) => {
      const clamped = Math.max(activeStartMs, Math.min(activeEndMs, ms));
      return margin.left + ((clamped - activeStartMs) / activeDurationMs) * chartWidth;
    },
    [activeStartMs, activeEndMs, activeDurationMs, margin.left, chartWidth],
  );

  const invertX = useCallback(
    (svgX: number) => {
      const relX = Math.max(margin.left, Math.min(margin.left + chartWidth, svgX));
      const fraction = (relX - margin.left) / chartWidth;
      return activeStartMs + fraction * activeDurationMs;
    },
    [activeStartMs, activeDurationMs, margin.left, chartWidth],
  );

  // Heart Rate Y domain & scale
  const { minHR, maxHR } = useMemo(() => {
    let rawMin = Infinity;
    let rawMax = -Infinity;
    for (const point of points) {
      const { value, status } = point.heart_rate_bpm;
      if (point.end_ms > activeStartMs && point.start_ms < activeEndMs &&
          status === "valid" && value != null && Number.isFinite(value)) {
        rawMin = Math.min(rawMin, value);
        rawMax = Math.max(rawMax, value);
      }
    }
    if (showH10Memory && h10Samples.length > 0) {
      for (const s of h10Samples) {
        if (s.value != null && Number.isFinite(s.value)) {
          rawMin = Math.min(rawMin, s.value);
          rawMax = Math.max(rawMax, s.value);
        }
      }
    }
    if (rawMin === Infinity) return { minHR: 50, maxHR: 180 };
    const min = Math.max(30, Math.floor((rawMin - 10) / 10) * 10);
    const max = Math.min(230, Math.ceil((rawMax + 10) / 10) * 10);
    return { minHR: min, maxHR: Math.max(min + 20, max) };
  }, [points, activeStartMs, activeEndMs, showH10Memory, h10Samples]);

  const yScaleHR = useCallback(
    (val: number) => {
      const clamped = Math.max(minHR, Math.min(maxHR, val));
      return topChartY + topChartH - ((clamped - minHR) / (maxHR - minHR)) * topChartH;
    },
    [minHR, maxHR, topChartY, topChartH],
  );

  // Movement Variance Y domain & scale (starts at 0.0)
  const { minAcc, maxAcc } = useMemo(() => {
    let rawMax = -Infinity;
    for (const point of points) {
      const { value, status } = point.acc_magnitude_std_g;
      if (point.end_ms > activeStartMs && point.start_ms < activeEndMs &&
          status === "valid" && value != null && Number.isFinite(value)) {
        rawMax = Math.max(rawMax, value);
      }
    }
    if (rawMax === -Infinity) rawMax = 0.5;
    const roundedMax = Math.max(0.5, Math.ceil(rawMax * 1.25 * 10) / 10);
    return { minAcc: 0.0, maxAcc: roundedMax };
  }, [points, activeStartMs, activeEndMs]);

  const yScaleAcc = useCallback(
    (val: number) => {
      const clamped = Math.max(minAcc, Math.min(maxAcc, val));
      return botChartY + botChartH - ((clamped - minAcc) / (maxAcc - minAcc)) * botChartH;
    },
    [minAcc, maxAcc, botChartY, botChartH],
  );

  // Downsampled points and paths
  const hrSamples = useMemo(
    () => decimatePoints(points, "heart_rate_bpm", activeStartMs, activeEndMs, chartWidth, timeline?.gaps),
    [points, activeStartMs, activeEndMs, chartWidth, timeline?.gaps],
  );

  const accSamples = useMemo(
    () => decimatePoints(points, "acc_magnitude_std_g", activeStartMs, activeEndMs, chartWidth, timeline?.gaps),
    [points, activeStartMs, activeEndMs, chartWidth, timeline?.gaps],
  );

  const hrLinePath = useMemo(
    () => buildSvgLinePath(hrSamples, xScale, yScaleHR),
    [hrSamples, xScale, yScaleHR],
  );

  const h10LinePath = useMemo(
    () => (h10Samples.length > 0 ? buildSvgLinePath(h10Samples, xScale, yScaleHR) : ""),
    [h10Samples, xScale, yScaleHR],
  );

  const accLinePath = useMemo(
    () => buildSvgLinePath(accSamples, xScale, yScaleAcc),
    [accSamples, xScale, yScaleAcc],
  );

  // Playhead position in capture clock
  const playheadCaptureMs = useMemo(() => {
    if (currentTime == null || !Number.isFinite(currentTime) || !isMergedVideo) {
      return null;
    }
    return mediaToCapture(currentTime, segments);
  }, [currentTime, isMergedVideo, segments]);

  const playheadX = useMemo(() => {
    if (
      playheadCaptureMs == null ||
      playheadCaptureMs < activeStartMs ||
      playheadCaptureMs > activeEndMs
    ) {
      return null;
    }
    return xScale(playheadCaptureMs);
  }, [playheadCaptureMs, activeStartMs, activeEndMs, xScale]);

  // Selection stays at the actual capture time, including missing sensor intervals.
  const hoverValues = useMemo(() => {
    if (hoverMs == null || !timeline) return null;
    return {
      heartRate: timelineValueAtTime(timeline, "heart_rate_bpm", hoverMs),
      movement: timelineValueAtTime(timeline, "acc_magnitude_std_g", hoverMs),
    };
  }, [hoverMs, timeline]);
  const h10HoverValue = useMemo(
    () => (parsedH10 && hoverMs != null ? h10MemoryValueAtTime(parsedH10, hoverMs) : null),
    [parsedH10, hoverMs],
  );
  const hoverMediaSec = hoverMs == null ? null : captureToMedia(hoverMs, segments);
  const hoverX = useMemo(() => {
    if (hoverMs == null || hoverMs < activeStartMs || hoverMs > activeEndMs) return null;
    return xScale(hoverMs);
  }, [hoverMs, activeStartMs, activeEndMs, xScale]);

  // Time ticks
  const xTicks = useMemo(() => {
    const tickCount = 6;
    const step = activeDurationMs / (tickCount - 1);
    const ticks: { ms: number; label: string; x: number }[] = [];
    for (let i = 0; i < tickCount; i++) {
      const ms = activeStartMs + i * step;
      ticks.push({
        ms,
        label: formatTimelineTime(ms),
        x: xScale(ms),
      });
    }
    return ticks;
  }, [activeStartMs, activeDurationMs, xScale]);

  // HR Y-axis ticks
  const hrTicks = useMemo(() => {
    const mid = Math.round((minHR + maxHR) / 2);
    return [
      { val: minHR, y: yScaleHR(minHR) },
      { val: mid, y: yScaleHR(mid) },
      { val: maxHR, y: yScaleHR(maxHR) },
    ];
  }, [minHR, maxHR, yScaleHR]);

  // Acc Y-axis ticks
  const accTicks = useMemo(() => {
    const mid = Number(((minAcc + maxAcc) / 2).toFixed(2));
    return [
      { val: minAcc.toFixed(2), y: yScaleAcc(minAcc) },
      { val: mid.toFixed(2), y: yScaleAcc(mid) },
      { val: maxAcc.toFixed(2), y: yScaleAcc(maxAcc) },
    ];
  }, [minAcc, maxAcc, yScaleAcc]);

  // Pointer event handlers for crosshair, drag-to-zoom, and seek
  const getSvgPoint = useCallback((e: React.PointerEvent<SVGSVGElement>) => {
    if (!svgRef.current) return null;
    const rect = svgRef.current.getBoundingClientRect();
    const relX = (e.clientX - rect.left) / rect.width;
    const svgX = relX * svgWidth;
    return svgX;
  }, [svgWidth]);

  const handlePointerDown = useCallback(
    (e: React.PointerEvent<SVGSVGElement>) => {
      const svgX = getSvgPoint(e);
      if (svgX == null) return;
      e.currentTarget.setPointerCapture(e.pointerId);
      const ms = invertX(svgX);
      setDragState({ startMs: ms, currentMs: ms });
      setHoverMs(ms);
    },
    [getSvgPoint, invertX],
  );

  const handlePointerMove = useCallback(
    (e: React.PointerEvent<SVGSVGElement>) => {
      const svgX = getSvgPoint(e);
      if (svgX == null) return;
      const ms = invertX(svgX);
      setHoverMs(ms);

      if (dragState) {
        setDragState((prev) => (prev ? { ...prev, currentMs: ms } : null));
      }
    },
    [getSvgPoint, invertX, dragState],
  );

  const handlePointerUp = useCallback(
    (e: React.PointerEvent<SVGSVGElement>) => {
      if (e.currentTarget.hasPointerCapture(e.pointerId)) {
        e.currentTarget.releasePointerCapture(e.pointerId);
      }
      if (!dragState) return;
      const startX = xScale(dragState.startMs);
      const endX = xScale(dragState.currentMs);
      const distance = Math.abs(endX - startX);

      if (distance >= 15) {
        // Drag to zoom
        const newStart = Math.min(dragState.startMs, dragState.currentMs);
        const newEnd = Math.max(dragState.startMs, dragState.currentMs);
        if (newEnd - newStart >= 3000) {
          setZoomRange([newStart, newEnd]);
        }
      } else {
        // Single click -> seek video if available
        const clickedMs = dragState.startMs;
        const mediaSec = captureToMedia(clickedMs, segments);
        if (mediaSec != null && onSeekMedia && isMergedVideo) {
          onSeekMedia(mediaSec);
        }
      }

      setDragState(null);
    },
    [dragState, xScale, segments, onSeekMedia, isMergedVideo],
  );

  const handlePointerLeave = useCallback(() => {
    if (!dragState) {
      setHoverMs(null);
    }
  }, [dragState]);

  const handleKeyDown = useCallback(
    (e: React.KeyboardEvent<HTMLDivElement>) => {
      if (timelineEndMs <= 0) return;
      const stepMs = e.shiftKey ? 5000 : 1000;
      const current = hoverMs ?? activeStartMs;

      if (e.key === "ArrowLeft") {
        e.preventDefault();
        const nextMs = Math.max(activeStartMs, current - stepMs);
        setHoverMs(nextMs);
      } else if (e.key === "ArrowRight") {
        e.preventDefault();
        const nextMs = Math.min(activeEndMs, current + stepMs);
        setHoverMs(nextMs);
      } else if (e.key === "Enter" || e.key === " ") {
        e.preventDefault();
        setHoverMs(current);
        if (onSeekMedia && isMergedVideo) {
          const mediaSec = captureToMedia(current, segments);
          if (mediaSec != null) {
            onSeekMedia(mediaSec);
          }
        }
      } else if (e.key === "Escape") {
        setZoomRange(null);
      }
    },
    [
      timelineEndMs,
      hoverMs,
      activeStartMs,
      activeEndMs,
      onSeekMedia,
      isMergedVideo,
      segments,
    ],
  );

  const statusActions = (
    <>
      {reprocessError && (
        <p role="alert" className="mt-2 text-sm text-error">
          {labels.reprocessFailed} {reprocessError}
        </p>
      )}
      {onRefreshStatus && (
        <button type="button" className="mt-2 text-sm text-accent underline" onClick={onRefreshStatus}>
          {labels.refreshStatus}
        </button>
      )}
    </>
  );

  // States: loading, pending, empty, failed
  if (isLoading || timelineResponse?.status === "pending") {
    return (
      <section
        className="rounded-xl border border-border bg-bg-elevated p-5 mb-6"
        aria-label={labels.title}
      >
        <div className="flex items-center justify-between mb-3">
          <h2 className="font-semibold text-text-primary">{labels.title}</h2>
          <span className="inline-flex rounded-md bg-accent/20 px-2 py-1 text-xs text-accent">
            {labels.processing}
          </span>
        </div>
        <div className="flex items-center justify-center py-12 text-sm text-text-muted">
          <div className="w-5 h-5 border-2 border-accent border-t-transparent rounded-full animate-spin mr-3" />
          {labels.processing}
        </div>
        {statusActions}
      </section>
    );
  }

  if (timelineResponse?.status === "failed") {
    return (
      <section
        className="rounded-xl border border-border bg-bg-elevated p-5 mb-6"
        aria-label={labels.title}
      >
        <div className="flex items-center justify-between mb-2">
          <h2 className="font-semibold text-text-primary">{labels.title}</h2>
          <span className="inline-flex rounded-md bg-error/20 px-2 py-0.5 text-xs font-medium text-error">
            Failed
          </span>
        </div>
        <p className="text-sm text-error mb-3">{labels.failed}</p>
        {onReprocess && (
          <button
            type="button"
            onClick={() => void onReprocess()}
            disabled={isReprocessing}
            className="inline-flex items-center rounded-lg bg-accent px-3 py-1.5 text-xs font-medium text-white hover:bg-accent/90 disabled:opacity-50 focus:outline-none focus:ring-2 focus:ring-accent cursor-pointer"
          >
            {isReprocessing ? labels.reprocessing : labels.reprocess}
          </button>
        )}
        {statusActions}
      </section>
    );
  }

  if (!timeline || timelineEndMs <= 0) {
    const isPastSession = timelineResponse?.reason === "timeline_not_generated";
    return (
      <section
        className="rounded-xl border border-border bg-bg-elevated p-5 mb-6"
        aria-label={labels.title}
      >
        <h2 className="font-semibold text-text-primary mb-2">{labels.title}</h2>
        <p className="text-sm text-text-muted">
          {isPastSession ? labels.unavailable : labels.empty}
        </p>
        {statusActions}
      </section>
    );
  }

  return (
    <section
      className="rounded-xl border border-border bg-bg-elevated p-5 mb-6 focus:outline-none focus:ring-1 focus:ring-accent"
      aria-label={labels.title}
      tabIndex={0}
      onKeyDown={handleKeyDown}
      role="region"
    >
      {statusActions}
      {/* Header */}
      <div className="flex flex-wrap items-center justify-between gap-3 mb-3">
        <div className="flex items-center gap-3">
          <h2 className="font-semibold text-text-primary">{labels.title}</h2>
          <span className="text-xs text-text-secondary">
            {formatTimelineTime(activeStartMs)} – {formatTimelineTime(activeEndMs)}
          </span>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          <div className="inline-flex rounded-lg border border-border bg-bg-secondary p-0.5" role="group" aria-label="차트 지표 선택">
            {(
              [
                { id: "both", label: "전체" },
                { id: "hr", label: "심박수" },
                { id: "acc", label: "움직임" },
              ] as const
            ).map((opt) => (
              <button
                key={opt.id}
                type="button"
                aria-pressed={metricView === opt.id}
                onClick={() => setMetricView(opt.id)}
                className={`min-h-9 sm:min-h-7 rounded-md px-2.5 py-1 text-xs font-medium transition-colors ${
                  metricView === opt.id
                    ? "bg-accent/20 text-accent"
                    : "text-text-secondary hover:text-text-primary"
                }`}
              >
                {opt.label}
              </button>
            ))}
          </div>
          {zoomRange && (
            <button
              type="button"
              onClick={() => setZoomRange(null)}
              className="min-h-9 sm:min-h-7 rounded-lg border border-border px-2.5 py-1 text-xs font-medium text-text-secondary hover:bg-bg-secondary focus:outline-none focus:ring-2 focus:ring-accent"
            >
              {labels.resetZoom}
            </button>
          )}
          <span className="text-xs text-text-muted hidden sm:inline">
            {labels.zoomHint}
          </span>
        </div>
      </div>

      {/* Video sync notice if not merged */}
      {!isMergedVideo && (
        <div className="mb-3 rounded-md bg-warning/10 border border-warning/30 px-3 py-2 text-xs text-warning flex items-center gap-2">
          <span>ℹ️</span>
          <span>{labels.videoSyncNotice}</span>
        </div>
      )}

      {/* H10 Memory Comparison Bar */}
      {comparison && (
        <div className="mb-3 rounded-lg border border-emerald-500/30 bg-emerald-500/10 px-3 py-2 text-xs flex flex-wrap items-center justify-between gap-2">
          <div className="flex flex-wrap items-center gap-3 text-text-secondary">
            <span className="inline-flex items-center gap-1.5 font-medium text-emerald-400">
              <span className="h-2 w-2 rounded-full bg-emerald-400" />
              H10 내부 저장 비교
            </span>
            <span>샘플 {comparison.totalMemorySamples.toLocaleString()}개</span>
            {comparison.meanAbsDiff !== null && (
              <span>
                실시간 대비 오차: 평균{" "}
                <strong className="font-mono text-emerald-300">
                  ±{comparison.meanAbsDiff.toFixed(2)} bpm
                </strong>
                {comparison.maxAbsDiff !== null && (
                  <span className="text-text-muted">
                    {" "}(최대 {comparison.maxAbsDiff.toFixed(2)} bpm)
                  </span>
                )}
              </span>
            )}
            {comparison.gapFilledSeconds > 0 && (
              <span className="text-amber-400 font-medium">
                ⚡ 실시간 누락 보완 {comparison.gapFilledSeconds}초
              </span>
            )}
          </div>
          <button
            type="button"
            onClick={() => setShowH10Memory((prev) => !prev)}
            className="rounded border border-emerald-500/40 px-2 py-0.5 text-xs text-emerald-300 hover:bg-emerald-500/20 cursor-pointer"
          >
            {showH10Memory ? "H10 선 숨기기" : "H10 선 표시"}
          </button>
        </div>
      )}

      {/* Hover Information Bar */}
      <div className="mb-2 flex min-h-[32px] flex-wrap items-center gap-x-3 gap-y-1.5 rounded-md border border-border/40 bg-bg-secondary/30 px-2.5 py-1.5 font-mono text-xs">
        {hoverValues && hoverMs != null ? (
          <>
            <span className="inline-flex items-center gap-1 whitespace-nowrap text-text-primary">
              ⏱ {formatTimelineTime(hoverMs)}
            </span>
            <span className="inline-flex items-center gap-1 whitespace-nowrap text-rose-400">
              ♥ {labels.heartRate}:{" "}
              {hoverValues.heartRate.status === "valid" && hoverValues.heartRate.value !== null
                ? `${Number.isInteger(hoverValues.heartRate.value) ? hoverValues.heartRate.value : hoverValues.heartRate.value.toFixed(2)} ${labels.heartRateUnit}`
                : getStatusLabel(hoverValues.heartRate.status)}
            </span>
            {showH10Memory && h10HoverValue && (
              <span className="inline-flex items-center gap-1 whitespace-nowrap text-emerald-400">
                💾 H10 저장:{" "}
                {h10HoverValue.status === "valid" && h10HoverValue.value !== null
                  ? `${Number.isInteger(h10HoverValue.value) ? h10HoverValue.value : h10HoverValue.value.toFixed(2)} bpm`
                  : getStatusLabel(h10HoverValue.status)}
                {hoverValues.heartRate.status === "valid" &&
                  h10HoverValue.status === "valid" &&
                  hoverValues.heartRate.value !== null &&
                  h10HoverValue.value !== null && (
                    <span className="text-text-muted ml-0.5 font-sans text-[11px]">
                      ({(() => {
                        const delta = h10HoverValue.value - hoverValues.heartRate.value;
                        const absDelta = Math.abs(delta);
                        const formattedDelta = absDelta < 0.005 ? "0.00" : `${delta > 0 ? "+" : "-"}${absDelta.toFixed(2)}`;
                        return `${formattedDelta} bpm`;
                      })()})
                    </span>
                  )}
              </span>
            )}
            <span className="inline-flex items-center gap-1 whitespace-nowrap text-sky-400">
              ⚡ {labels.movementVariance}:{" "}
              {hoverValues.movement.status === "valid" && hoverValues.movement.value != null
                ? `${hoverValues.movement.value.toFixed(2)} ${labels.movementVarianceUnit}`
                : getStatusLabel(hoverValues.movement.status)}
            </span>
            {isMergedVideo && (
              <span className="inline-flex items-center gap-1 whitespace-nowrap text-text-muted">
                🎬 영상: {hoverMediaSec != null ? formatTimelineTime(hoverMediaSec * 1000) : "—"}
              </span>
            )}
          </>
        ) : (
          <span className="text-text-muted font-sans text-xs">
            차트를 탭하거나 드래그해 해당 시점의 수치를 보고 영상을 이동하세요.
          </span>
        )}
      </div>

      {/* Interactive Dual SVG Chart */}
      <div className="relative select-none overflow-x-auto rounded-lg bg-bg-secondary/40 border border-border/50">
        <svg
          ref={svgRef}
          viewBox={`0 0 ${svgWidth} ${svgHeight}`}
          className="min-w-[520px] md:min-w-0 w-full h-auto cursor-crosshair touch-none"
          onPointerDown={handlePointerDown}
          onPointerMove={handlePointerMove}
          onPointerUp={handlePointerUp}
          onPointerLeave={handlePointerLeave}
          onPointerCancel={() => setDragState(null)}
          onDoubleClick={() => setZoomRange(null)}
          aria-label={labels.title}
        >
          <defs>
            <clipPath id={`${filterId}-clip`}>
              <rect
                x={margin.left}
                y={contentTopY}
                width={chartWidth}
                height={contentBottomY - contentTopY}
              />
            </clipPath>
          </defs>

          {/* Grid lines and ticks for Heart Rate */}
          {showHr && hrTicks.map((tick) => (
            <g key={`hr-${tick.val}`}>
              <line
                x1={margin.left}
                y1={tick.y}
                x2={margin.left + chartWidth}
                y2={tick.y}
                stroke="currentColor"
                className="text-border/40"
                strokeDasharray="3 3"
              />
              <text
                x={margin.left - 8}
                y={tick.y + 4}
                textAnchor="end"
                className="fill-text-muted text-xs font-mono"
              >
                {tick.val}
              </text>
            </g>
          ))}

          {/* Grid lines and ticks for Movement Variance */}
          {showAcc && accTicks.map((tick) => (
            <g key={`acc-${tick.val}`}>
              <line
                x1={margin.left}
                y1={tick.y}
                x2={margin.left + chartWidth}
                y2={tick.y}
                stroke="currentColor"
                className="text-border/40"
                strokeDasharray="3 3"
              />
              <text
                x={margin.left - 8}
                y={tick.y + 4}
                textAnchor="end"
                className="fill-text-muted text-xs font-mono"
              >
                {tick.val}
              </text>
            </g>
          ))}

          {/* Subchart Labels */}
          {showHr && (
            <text
              x={margin.left + 8}
              y={topChartY + 14}
              className="fill-rose-400 text-xs font-semibold"
            >
              ♥ {labels.heartRate} ({labels.heartRateUnit})
              {showH10Memory && h10LinePath && (
                <tspan dx="12" className="fill-emerald-400 font-normal">
                  💾 H10 저장 (점선)
                </tspan>
              )}
            </text>
          )}
          {showAcc && (
            <text
              x={margin.left + 8}
              y={botChartY + 14}
              className="fill-sky-400 text-xs font-semibold"
            >
              ⚡ {labels.movementVariance} ({labels.movementVarianceUnit})
            </text>
          )}

          {/* Data content group with clipping */}
          <g clipPath={`url(#${filterId}-clip)`}>
            {/* Pause Regions */}
            {(timeline.pauses ?? []).map((pause, idx) => {
              const pStart = Math.max(activeStartMs, pause.start_ms);
              const pEnd = Math.min(activeEndMs, pause.end_ms);
              if (pEnd <= pStart) return null;
              const x1 = xScale(pStart);
              const x2 = xScale(pEnd);
              const w = Math.max(1, x2 - x1);
              return (
                <g key={`pause-${idx}`}>
                  <rect
                    x={x1}
                    y={contentTopY}
                    width={w}
                    height={contentBottomY - contentTopY}
                    fill="currentColor"
                    className="text-zinc-500/20"
                  />
                  {w > 40 && (
                    <text
                      x={x1 + w / 2}
                      y={(contentTopY + contentBottomY) / 2}
                      textAnchor="middle"
                      className="fill-text-muted text-xs"
                    >
                      {labels.paused}
                    </text>
                  )}
                </g>
              );
            })}

            {/* Long Gap Regions */}
            {(timeline.gaps ?? []).map((gap, idx) => {
              const gStart = Math.max(activeStartMs, gap.start_ms);
              const gEnd = Math.min(activeEndMs, gap.end_ms);
              if (gEnd <= gStart) return null;
              const x1 = xScale(gStart);
              const x2 = xScale(gEnd);
              const w = Math.max(1, x2 - x1);

              const inTop = showHr && (gap.channel === "heart_rate" || gap.channel === "both");
              const inBot = showAcc && (gap.channel === "acc" || gap.channel === "both");

              return (
                <g key={`gap-${idx}`}>
                  {inTop && (
                    <rect
                      x={x1}
                      y={topChartY}
                      width={w}
                      height={topChartH}
                      fill="currentColor"
                      className="text-amber-500/15"
                    />
                  )}
                  {inBot && (
                    <rect
                      x={x1}
                      y={botChartY}
                      width={w}
                      height={botChartH}
                      fill="currentColor"
                      className="text-amber-500/15"
                    />
                  )}
                </g>
              );
            })}

            {/* Top Chart Line (Heart Rate) */}
            {showHr && hrLinePath && (
              <path
                d={hrLinePath}
                fill="none"
                stroke="#f43f5e"
                strokeWidth={1.75}
                strokeLinecap="round"
                strokeLinejoin="round"
              />
            )}

            {/* Top Chart Line (H10 Memory Heart Rate) */}
            {showHr && showH10Memory && h10LinePath && (
              <path
                d={h10LinePath}
                fill="none"
                stroke="#34d399"
                strokeWidth={1.75}
                strokeDasharray="4 2"
                strokeLinecap="round"
                strokeLinejoin="round"
              />
            )}

            {/* Bottom Chart Line (Movement Variance) */}
            {showAcc && accLinePath && (
              <path
                d={accLinePath}
                fill="none"
                stroke="#38bdf8"
                strokeWidth={1.75}
                strokeLinecap="round"
                strokeLinejoin="round"
              />
            )}

            {/* Playhead line (synced with video playback) */}
            {playheadX != null && (
              <g>
                <line
                  x1={playheadX}
                  y1={contentTopY}
                  x2={playheadX}
                  y2={contentBottomY}
                  stroke="#ef4444"
                  strokeWidth={2}
                />
                <polygon
                  points={`${playheadX - 4},${contentTopY} ${playheadX + 4},${contentTopY} ${playheadX},${contentTopY + 6}`}
                  fill="#ef4444"
                />
              </g>
            )}

            {/* Crosshair cursor */}
            {hoverX != null && (
              <line
                x1={hoverX}
                y1={contentTopY}
                x2={hoverX}
                y2={contentBottomY}
                stroke="currentColor"
                className="text-text-primary"
                strokeWidth={1}
                strokeDasharray="2 2"
              />
            )}

            {/* Drag-to-zoom selection overlay */}
            {dragState && (
              <rect
                x={Math.min(xScale(dragState.startMs), xScale(dragState.currentMs))}
                y={contentTopY}
                width={Math.abs(xScale(dragState.currentMs) - xScale(dragState.startMs))}
                height={contentBottomY - contentTopY}
                fill="rgba(56, 189, 248, 0.2)"
                stroke="#38bdf8"
                strokeWidth={1}
                strokeDasharray="2 2"
              />
            )}
          </g>

          {/* Time axis ticks at bottom */}
          {xTicks.map((t, i) => (
            <g key={`x-${t.ms}-${i}`}>
              <line
                x1={t.x}
                y1={contentBottomY}
                x2={t.x}
                y2={contentBottomY + 5}
                stroke="currentColor"
                className="text-border"
              />
              <text
                x={t.x}
                y={contentBottomY + 16}
                textAnchor="middle"
                className="fill-text-muted text-xs font-mono"
              >
                {t.label}
              </text>
            </g>
          ))}
        </svg>
      </div>

      {/* Footnote / Reference Note */}
      <p className="mt-3 text-xs text-text-muted">{labels.referenceOnlyNotice}</p>
    </section>
  );
});
