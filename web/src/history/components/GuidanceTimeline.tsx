import { memo, useEffect, useRef, useState } from 'react';
import { historyStatusLabel } from '../historyArchive';
import type {
  AnalysisFeedback,
  ChunkAnalysisResult,
} from '../../api/history';

interface Props {
  chunks: ChunkAnalysisResult[];
  currentTime: number;
  selectedChunkId?: number;
  feedbackByChunk: Map<number, AnalysisFeedback>;
  selectedReanalysisChunkIds: ReadonlySet<number>;
  bulkRunStatusByChunk: ReadonlyMap<number, string>;
  reanalysisBusy: boolean;
  reanalysisSelectionLimitReached: boolean;
  isOriginal?: boolean;
  canSeek?: boolean;
  onSeek: (time: number) => void;
  onInspect: (chunk: ChunkAnalysisResult) => void;
  onCorrect: (chunk: ChunkAnalysisResult) => void;
  onReanalyze: (chunk: ChunkAnalysisResult) => void;
  onToggleReanalysisSelection: (chunkId: number) => void;
}

const CHUNK_TIMELINE_PREVIEW_COUNT = 5;

function chunkStart(chunk: ChunkAnalysisResult) {
  return chunk.media_start_secs ?? null;
}

function chunkEnd(chunk: ChunkAnalysisResult) {
  return chunk.media_end_secs ?? null;
}

function formatTime(secs: number | null) {
  if (secs == null || !Number.isFinite(secs) || secs < 0) return '—';
  const m = Math.floor(secs / 60);
  const s = Math.floor(secs % 60);
  return `${m}:${s.toString().padStart(2, '0')}`;
}

function coachingText(output: string) {
  try {
    const parsed = JSON.parse(output) as Record<string, unknown>;
    const coaching = parsed.coaching_feedback ?? parsed.feedback;
    return typeof coaching === 'string' ? coaching : output;
  } catch {
    return output;
  }
}

function HeartRateBadge({ bpm }: { bpm: number }) {
  if (bpm <= 0) return null;
  const color = bpm > 160
    ? 'text-error bg-error/10'
    : bpm > 130
      ? 'text-warning bg-warning/10'
      : 'text-success bg-success/10';
  return (
    <span className={`inline-flex items-center gap-1 rounded-md px-1.5 py-0.5 font-mono text-xs ${color}`}>
      <svg className="h-3 w-3" fill="currentColor" viewBox="0 0 20 20" aria-hidden="true">
        <path d="M3.172 5.172a4 4 0 015.656 0L10 6.343l1.172-1.171a4 4 0 115.656 5.656L10 17.657l-6.828-6.829a4 4 0 010-5.656z" />
      </svg>
      {bpm}
      <span className="sr-only">beats per minute</span>
    </span>
  );
}

function StatusBadge({ status }: { status: string }) {
  const normalized = status.toUpperCase();
  const classes = normalized === 'COMPLETED'
    ? 'bg-success/10 text-success'
    : normalized === 'CANCELLED'
      ? 'bg-bg-secondary text-text-muted'
    : normalized === 'FAILED'
      ? 'bg-error/10 text-error'
      : 'bg-warning/10 text-warning';
  return (
    <span className={`rounded px-1.5 py-0.5 text-[11px] font-medium ${classes}`}>
      {historyStatusLabel(normalized).replaceAll('_', ' ')}
    </span>
  );
}

function correctedLabel(feedback: AnalysisFeedback) {
  const correction = feedback.correction;
  if (correction?.movement_name) return correction.movement_name;
  if (correction?.activity_state) return correction.activity_state.replaceAll('_', ' ');
  if (feedback.corrected_movement) return feedback.corrected_movement;
  if (feedback.corrected_activity_state) {
    return feedback.corrected_activity_state.replaceAll('_', ' ');
  }
  return 'Correction saved';
}

function bulkStatusClasses(status: string) {
  if (status === 'COMPLETED') return 'border-success/20 bg-success/5 text-success';
  if (status === 'QUEUED' || status === 'RUNNING') {
    return 'border-warning/20 bg-warning/5 text-warning';
  }
  return 'border-error/20 bg-error/5 text-error';
}

export const GuidanceTimeline = memo(function GuidanceTimeline({
  chunks,
  currentTime,
  selectedChunkId,
  feedbackByChunk,
  selectedReanalysisChunkIds,
  bulkRunStatusByChunk,
  reanalysisBusy,
  reanalysisSelectionLimitReached,
  isOriginal = true,
  canSeek = true,
  onSeek,
  onInspect,
  onCorrect,
  onReanalyze,
  onToggleReanalysisSelection,
}: Props) {
  const sorted = [...chunks].sort((a, b) => {
    const aStart = chunkStart(a);
    const bStart = chunkStart(b);
    if (aStart == null) return bStart == null ? a.id - b.id : 1;
    if (bStart == null) return -1;
    return aStart - bStart;
  });
  const [showAllChunks, setShowAllChunks] = useState(false);
  const activeIndex = sorted.findIndex((chunk) => {
    const start = chunkStart(chunk);
    const end = chunkEnd(chunk);
    return start != null && end != null && currentTime >= start && currentTime < end;
  });
  const activeChunkId = sorted[activeIndex]?.id;
  const focusIndex =
    activeIndex >= 0
      ? activeIndex
      : selectedChunkId != null
        ? Math.max(0, sorted.findIndex((chunk) => chunk.id === selectedChunkId))
        : 0;
  const startSlice = Math.max(
    0,
    Math.min(
      Math.max(0, sorted.length - CHUNK_TIMELINE_PREVIEW_COUNT),
      focusIndex,
    ),
  );
  const visibleChunks = showAllChunks
    ? sorted
    : sorted.slice(startSlice, startSlice + CHUNK_TIMELINE_PREVIEW_COUNT);
  const activeRef = useRef<HTMLLIElement | null>(null);
  const containerRef = useRef<HTMLOListElement | null>(null);

  useEffect(() => {
    if (!activeRef.current || !containerRef.current) return;
    const containerRect = containerRef.current.getBoundingClientRect();
    const activeRect = activeRef.current.getBoundingClientRect();
    if (activeRect.top < containerRect.top || activeRect.bottom > containerRect.bottom) {
      activeRef.current.scrollIntoView({ behavior: 'smooth', block: 'nearest' });
    }
  }, [activeIndex, showAllChunks]);

  return (
    <section className="rounded-xl border border-border bg-bg-elevated p-4 sm:p-5" aria-labelledby="chunk-timeline-heading">
      <div className="mb-4 flex items-start justify-between gap-3">
        <div>
          <h2 id="chunk-timeline-heading" className="text-lg font-semibold text-text-primary">
            구간 피드백
          </h2>
          <p className="mt-0.5 text-xs text-text-muted">
            총 {sorted.length}개 구간 · 행을 탭하면 선택한 영상 위치로 이동합니다
          </p>
        </div>
        {sorted.length > 0 && (
          <span className="shrink-0 rounded-md bg-bg-tertiary px-2 py-1 text-xs font-medium text-text-secondary">
            {visibleChunks.length}/{sorted.length}
          </span>
        )}
      </div>

      {canSeek && !isOriginal && (
        <p className="mb-3 rounded-lg border border-warning/30 bg-warning/10 px-3 py-2 text-xs text-warning">
          현재 원본 영상이 아니므로 구간 이동이 잠겨 있습니다. 원본 영상에서 확인 가능합니다.
        </p>
      )}

      {sorted.length === 0 ? (
        <p className="text-sm text-text-muted">구간 분석 데이터가 없습니다.</p>
      ) : (
        <ol
          id="chunk-timeline-list"
          ref={containerRef}
          className="max-h-[620px] space-y-2 overflow-y-auto pr-1 scroll-smooth"
          style={{ scrollbarWidth: 'thin', scrollbarColor: '#3f3f46 transparent' }}
        >
          {visibleChunks.map((chunk) => {
            const isActive = chunk.id === activeChunkId;
            const isSelected = chunk.id === selectedChunkId;
            const isSelectedForReanalysis = selectedReanalysisChunkIds.has(chunk.id);
            const feedback = feedbackByChunk.get(chunk.id);
            const bulkRunStatus = bulkRunStatusByChunk.get(chunk.id);
            const movement = chunk.exercise_type
              ?? chunk.structured_inference?.observed_movement_name
              ?? null;
            const coaching = coachingText(chunk.output || '');
            const start = chunkStart(chunk);
            const end = chunkEnd(chunk);
            const hasVerifiedMediaStart = start != null && Number.isFinite(start) && start >= 0;
            const rowCanSeek = canSeek && isOriginal && hasVerifiedMediaStart;
            const unavailableReason = !canSeek
              ? '영상 없음'
              : !isOriginal
                ? '원본 영상에서 확인 가능'
                : '영상 위치 확인 불가';

            return (
              <li
                key={chunk.id}
                ref={isActive ? activeRef : null}
                className={`rounded-lg border p-3 transition-colors ${
                  isSelected
                    ? 'border-accent/60 bg-accent/10'
                    : isActive
                      ? 'border-accent/30 bg-accent/5'
                      : 'border-transparent bg-bg-secondary/60'
                }`}
              >
                <div className="flex flex-wrap items-center justify-between gap-2 mb-2">
                  <label className="min-h-8 inline-flex cursor-pointer items-center gap-1.5 rounded px-1.5 py-0.5 text-xs font-medium text-text-secondary focus-within:ring-2 focus-within:ring-accent">
                    <input
                      type="checkbox"
                      checked={isSelectedForReanalysis}
                      onChange={() => onToggleReanalysisSelection(chunk.id)}
                      disabled={reanalysisBusy || (!isSelectedForReanalysis && reanalysisSelectionLimitReached)}
                      className="h-4 w-4 accent-accent disabled:cursor-not-allowed"
                    />
                    선택
                    <span className="sr-only">구간 {chunk.id} 일괄 재분석 선택</span>
                  </label>
                  <div className="flex items-center gap-2">
                    <StatusBadge status={chunk.status} />
                    <HeartRateBadge bpm={chunk.heart_rate_bpm || 0} />
                  </div>
                </div>

                <button
                  type="button"
                  disabled={!rowCanSeek}
                  onClick={() => {
                    if (rowCanSeek && start != null) onSeek(start);
                  }}
                  title={rowCanSeek ? `${formatTime(start)} 위치로 영상 이동` : unavailableReason}
                  className={`w-full rounded-md text-left transition-colors focus-visible:outline-2 focus-visible:outline-accent ${
                    rowCanSeek
                      ? 'hover:bg-bg-tertiary/50 cursor-pointer p-1 -m-1'
                      : 'opacity-80 cursor-not-allowed'
                  }`}
                >
                  <div className="flex flex-wrap items-center gap-2">
                    <span className="font-mono text-xs font-semibold text-accent">
                      {formatTime(start)}–{formatTime(end)}
                    </span>
                    {movement && (
                      <span className="rounded bg-bg-tertiary px-2 py-0.5 text-xs font-medium text-text-primary">
                        {movement}
                      </span>
                    )}
                  </div>
                  {coaching && (
                    <p className="mt-1.5 line-clamp-2 text-xs leading-relaxed text-text-secondary">
                      {coaching}
                    </p>
                  )}
                </button>

                {feedback && (
                  <p className="mt-2 rounded-md border border-success/20 bg-success/5 px-2 py-1.5 text-xs text-success">
                    사용자 수정: {correctedLabel(feedback)}
                  </p>
                )}

                {bulkRunStatus && (
                  <p className={`mt-2 rounded-md border px-2 py-1.5 text-xs ${bulkStatusClasses(bulkRunStatus)}`}>
                    일괄 재분석: {bulkRunStatus.replaceAll('_', ' ').toLowerCase()}
                  </p>
                )}

                <div className="mt-3 flex flex-wrap gap-2">
                  {rowCanSeek ? (
                    <button
                      type="button"
                      onClick={() => {
                        if (start != null) onSeek(start);
                      }}
                      className="min-h-10 sm:min-h-8 rounded-md border border-accent/40 bg-accent/10 px-2.5 py-1.5 text-xs font-medium text-accent hover:bg-accent/20 focus:outline-none focus:ring-2 focus:ring-accent"
                    >
                      영상 이동
                    </button>
                  ) : (
                    <button
                      type="button"
                      disabled
                      className="min-h-10 sm:min-h-8 rounded-md border border-border px-2.5 py-1.5 text-xs font-medium text-text-muted opacity-60 cursor-not-allowed"
                    >
                      {unavailableReason}
                    </button>
                  )}
                  <button
                    type="button"
                    onClick={() => onInspect(chunk)}
                    aria-pressed={isSelected}
                    className="min-h-10 sm:min-h-8 rounded-md border border-border px-2.5 py-1.5 text-xs font-medium text-text-secondary hover:bg-bg-tertiary hover:text-text-primary focus:outline-none focus:ring-2 focus:ring-accent"
                  >
                    상세 검사
                  </button>
                  <button
                    type="button"
                    onClick={() => onCorrect(chunk)}
                    className="min-h-10 sm:min-h-8 rounded-md border border-border px-2.5 py-1.5 text-xs font-medium text-text-secondary hover:bg-bg-tertiary hover:text-text-primary focus:outline-none focus:ring-2 focus:ring-accent"
                  >
                    {feedback ? '수정 편집' : '수정'}
                  </button>
                  <button
                    type="button"
                    onClick={() => onReanalyze(chunk)}
                    disabled={reanalysisBusy}
                    className="min-h-10 sm:min-h-8 rounded-md border border-accent/40 px-2.5 py-1.5 text-xs font-medium text-accent hover:bg-accent/10 focus:outline-none focus:ring-2 focus:ring-accent disabled:cursor-not-allowed disabled:opacity-40"
                  >
                    재분석
                  </button>
                </div>
              </li>
            );
          })}
        </ol>
      )}

      {sorted.length > CHUNK_TIMELINE_PREVIEW_COUNT && (
        <button
          type="button"
          onClick={() => setShowAllChunks((current) => !current)}
          aria-expanded={showAllChunks}
          aria-controls="chunk-timeline-list"
          className="mt-3 min-h-10 w-full rounded-lg border border-border px-3 py-2 text-sm font-semibold text-accent transition-colors hover:border-accent/40 hover:bg-accent/10 focus:outline-none focus:ring-2 focus:ring-accent"
        >
          {showAllChunks ? '요약 보기' : `전체 ${sorted.length}개 구간 보기`}
        </button>
      )}
    </section>
  );
});
