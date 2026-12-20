import { memo, useEffect, useId, useMemo, useState } from "react";
import {
  keepPreviousData,
  useMutation,
  useQuery,
  useQueryClient,
} from "@tanstack/react-query";
import type { AnalysisResult } from "../../api/history";
import {
  enrichmentPending,
  getEnrichment,
  startEnrichment,
  type AgenticObservation,
} from "../../api/enrichment";
import {
  analysisSegments,
  legacyOverallSummary,
} from "../analysisPresentation";
import {
  formatHighlightTimestamp,
  parseHighlightSegments,
  parseHighlightTimestamp,
} from "../highlights";
import { AnalysisMarkdown, AnalysisOriginal } from "./AnalysisMarkdown";
import { historyPollInterval, historyPollingStopped, resetHistoryPolling } from "../historyPolling";

const statuses: Record<string, string> = {
  pending: "대기 중",
  preparing: "영상 준비 중",
  running: "추가 분석 중",
  completed: "완료",
  partial: "일부 실패",
  failed: "실패",
  interrupted: "중단됨",
  stale: "원본 변경됨",
};
const classification: Record<string, string> = {
  best_form: "좋은 동작",
  worst_form: "확인할 자세",
  mixed_form: "복합 관찰",
  fatigue_point: "피로 징후",
  key_moment: "주요 장면",
};
const button =
  "rounded-lg border border-border px-3 py-2 text-sm text-accent hover:bg-accent/10 focus-visible:outline-2 focus-visible:outline-accent disabled:opacity-40";
function AdditionalObservation({
  observation,
  seek,
  canSeek,
}: {
  observation: AgenticObservation;
  seek: (time: number) => void;
  canSeek: boolean;
}) {
  const target: Record<string, string> = {
    confirmed: "대상 식별됨",
    unclear: "대상 불명확",
    absent: "대상 보이지 않음",
  };
  const activity: Record<string, string> = {
    exercise: "운동 관찰",
    none: "운동 없음",
    unclear: "운동 여부 불명확",
  };
  return (
    <div className="space-y-3">
      <p className="text-xs text-text-secondary">
        {target[observation.target_status]} · {activity[observation.activity]}
      </p>
      <p className="font-medium">
        {observation.movement === "Unknown"
          ? "운동명 불명확"
          : observation.movement}
      </p>
      <AnalysisMarkdown text={observation.direct_observation} onSeek={canSeek ? seek : undefined} />
      <AnalysisMarkdown text={observation.continuity} onSeek={canSeek ? seek : undefined} />
      {observation.evidence?.map((e, i) => (
        <div key={i}>
          <button
            className={button}
            disabled={!canSeek}
            onClick={() => seek(e.start)}
          >
            {formatHighlightTimestamp(e.start)}–
            {formatHighlightTimestamp(e.end)} 이동
          </button>
          <AnalysisMarkdown text={e.observation} onSeek={canSeek ? seek : undefined} />
        </div>
      ))}
      {observation.noteworthy?.map((t, i) => (
        <AnalysisMarkdown key={i} text={t} onSeek={canSeek ? seek : undefined} />
      ))}
      {observation.limitations?.length > 0 && (
        <div className="rounded-lg bg-bg-secondary p-3">
          <h5 className="text-sm font-medium">관찰 한계</h5>
          {observation.limitations.map((t, i) => (
            <AnalysisMarkdown key={i} text={t} onSeek={canSeek ? seek : undefined} />
          ))}
        </div>
      )}
    </div>
  );
}
export const AnalysisOverview = memo(function AnalysisOverview({
  analysis,
  seek,
  seekHighlight,
  canSeek,
  isOriginal = true,
  onSwitchToOriginal,
  readOnly = false,
}: {
  analysis: AnalysisResult;
  /** Seeks to an exact timestamp (observations and evidence). */
  seek: (time: number) => void;
  /** Seeks to a highlight start, applying the legacy pre-roll. */
  seekHighlight: (startSeconds: number, version?: number) => void;
  canSeek: boolean;
  isOriginal?: boolean;
  onSwitchToOriginal?: () => void;
  readOnly?: boolean;
}) {
  const [open, setOpen] = useState<string | null>(null);
  const id = useId();
  const client = useQueryClient();
  // Not keyed on updated_at: unrelated row writes must not reset the query.
  // Callers that change the output invalidate ["analysis-enrichment", sessionId].
  const key = [
    "analysis-enrichment",
    analysis.session_id,
    analysis.highlight_segments,
  ];
  const query = useQuery({
    queryKey: key,
    queryFn: () => getEnrichment(analysis.session_id),
    enabled: analysis.status.toLowerCase() === "completed",
    placeholderData: keepPreviousData,
    retry: false,
    refetchInterval: (q) => {
      if (readOnly) return false;
      const isPending =
        enrichmentPending(q.state.data?.analysis.status) ||
        enrichmentPending(q.state.data?.summary.status);
      const work = isPending
        ? JSON.stringify([q.state.data?.analysis.run_id, q.state.data?.summary.run_id])
        : undefined;
      return historyPollInterval(q, work, true);
    },
  });
  const mutation = useMutation({
    mutationFn: (agentic: boolean) =>
      startEnrichment(analysis.session_id, agentic),
    onSuccess: () => {
      resetHistoryPolling(client, key);
      return client.invalidateQueries({ queryKey: key });
    },
  });
  const pollingStopped = historyPollingStopped(client, key, query.dataUpdatedAt);
  const summary = query.data?.summary ?? analysis.analysis_summary;
  const content = summary?.result ?? summary?.last_success;
  const legacy = legacyOverallSummary(analysis.output);
  const batch = query.data?.analysis;
  const costRevision = JSON.stringify([
    summary?.run_id, summary?.status, summary?.updated_at,
    batch?.run_id, batch?.status,
    batch?.items?.map((item) => [item.key, item.status]),
  ]);
  const hasEnrichment = Boolean(query.data);
  useEffect(() => {
    if (!hasEnrichment) return;
    void client.invalidateQueries({ queryKey: ["session-cost", analysis.session_id] });
    void client.invalidateQueries({ queryKey: ["total-cost"] });
  }, [client, analysis.session_id, costRevision, hasEnrichment]);
  const highlights = useMemo(
    () => parseHighlightSegments(analysis.highlight_segments),
    [analysis.highlight_segments],
  );
  const segments = useMemo(
    () => analysisSegments(analysis.output),
    [analysis.output],
  );
  const effectiveCanSeek = canSeek && isOriginal;
  const inlineSeek = effectiveCanSeek ? seek : undefined;
  return (
    <div className="min-w-0 space-y-6">
      <section aria-labelledby={`${id}-summary`} className="min-w-0">
        <div className="mb-4 flex flex-wrap items-center justify-between gap-3">
          <h3 id={`${id}-summary`} className="text-lg font-semibold">
            전체 요약
          </h3>
          <span className="text-xs text-text-secondary">
            {enrichmentPending(batch?.status)
              ? "추가 분석 중"
              : summary?.stage === "agentic" && summary.status === "completed"
                ? "Agentic 반영"
                : "기존 분석 기준"}
          </span>
        </div>
        {content ? (
          <div className="space-y-4">
            <AnalysisMarkdown text={content.overview} onSeek={inlineSeek} />
            {(
              [
                ["주요 강점", content.strengths],
                ["개선 및 확인 사항", content.improvements],
                ["분석 한계", content.limitations],
              ] as const
            ).map(
              ([title, values]) =>
                values?.length > 0 && (
                  <details
                    key={title}
                    className="rounded-lg border border-border/70 bg-bg-secondary/40 px-3 py-2"
                  >
                    <summary className="min-h-9 flex cursor-pointer items-center justify-between gap-2 text-sm font-semibold text-text-primary">
                      <span>{title}</span>
                      <span className="text-xs font-normal text-text-muted">
                        {values.length}건
                      </span>
                    </summary>
                    <ul className="mt-2.5 space-y-2">
                      {values.map((value, i) => (
                        <li key={i}>
                          <AnalysisMarkdown text={value} onSeek={inlineSeek} />
                        </li>
                      ))}
                    </ul>
                  </details>
                ),
            )}
          </div>
        ) : legacy ? (
          <>
            <span className="text-xs text-text-secondary">
              기존 JSON의 임시 요약
            </span>
            <AnalysisMarkdown text={legacy} onSeek={inlineSeek} />
          </>
        ) : (
          <p className="text-sm text-text-secondary">
            전체 요약이 아직 없습니다. 기존 분석은 아래 원문에서 확인할 수
            있습니다.
          </p>
        )}
        {summary?.updated_at && (
          <p className="mt-3 text-xs text-text-secondary">
            갱신 {new Date(summary.updated_at).toLocaleString()}
          </p>
        )}
        {summary?.error && (
          <p role="status" className="mt-2 text-sm text-warning">
            {summary.error}
          </p>
        )}
        {!!summary?.failed && (
          <p className="mt-2 text-sm text-warning">
            추가 분석 {summary.failed}개 구간은 완료되지 않았습니다. 기존 관찰의
            정확성이 확인된 것은 아닙니다.
          </p>
        )}
        <button
          className={`${button} mt-3`}
          disabled={
            readOnly ||
            mutation.isPending ||
            enrichmentPending(summary?.status) ||
            analysis.status.toLowerCase() !== "completed"
          }
          onClick={() => mutation.mutate(false)}
        >
          {enrichmentPending(summary?.status)
            ? "요약 생성 중"
            : content
              ? "요약 재생성"
              : "요약 생성"}
        </button>
      </section>
      <section
        aria-labelledby={`${id}-highlights`}
        className="min-w-0 border-t border-border pt-5"
      >
        <div className="mb-3 flex flex-wrap items-center justify-between gap-3">
          <h3 id={`${id}-highlights`} className="text-lg font-semibold">
            주요 하이라이트{" "}
            <span className="text-sm text-text-secondary">{highlights.length}</span>
          </h3>
          {query.data?.enabled && (
            <button
              className={button}
              disabled={
                readOnly ||
                mutation.isPending ||
                enrichmentPending(batch?.status) ||
                !highlights.length
              }
              onClick={() => mutation.mutate(true)}
            >
              {enrichmentPending(batch?.status)
                ? "추가 분석 중"
                : batch?.run_id
                  ? "Agentic 재분석"
                  : "Agentic 추가 분석"}
            </button>
          )}
        </div>
        <p className="mb-4 text-xs leading-relaxed text-text-secondary">
          기존 관찰과 독립적인 추가 관찰을 비교합니다. 카드를 펼쳐도 영상은
          재생되지 않습니다.
        </p>
        {canSeek && !isOriginal && (
          <div className="mb-3 flex flex-wrap items-center justify-between gap-2 rounded-lg border border-warning/30 bg-warning/10 px-3 py-2 text-xs text-warning">
            <span>원본(Original) 영상에서 타임스탬프 및 하이라이트 위치로 정확히 이동할 수 있습니다.</span>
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
        {batch?.error && (
          <p className="mb-3 text-sm text-warning">{batch.error}</p>
        )}
        <div className="space-y-3">
          {highlights.map((h, index) => {
            const item =
              batch?.status !== "stale"
                ? batch?.items?.find(
                    (it) =>
                      parseHighlightTimestamp(it.highlight.start) ===
                        h.startSeconds &&
                      parseHighlightTimestamp(it.highlight.end) ===
                        h.endSeconds,
                  )
                : undefined;
            const cardKey = `${analysis.highlight_segments}:${index}`;
            const expanded = open === cardKey;
            const observation = item?.result ?? item?.last_success;
            const connected = segments.filter(
              (s) => s.start <= h.startSeconds && s.end >= h.endSeconds,
            );
            return (
              <article
                key={cardKey}
                className="min-w-0 overflow-hidden rounded-xl border border-border"
              >
                <div className="flex items-center justify-between gap-2 p-4">
                  <h4 className="min-w-0 flex-1">
                    <button
                      type="button"
                      className="flex w-full items-center justify-between gap-3 text-left focus-visible:outline-2 focus-visible:outline-accent"
                      aria-expanded={expanded}
                      aria-controls={`${id}-highlight-${index}`}
                      onClick={() => setOpen(expanded ? null : cardKey)}
                    >
                      <span className="min-w-0">
                        <span className="block font-semibold">
                          {h.movement || "운동명 미확인"}
                        </span>
                        <span className="mt-1 block text-xs text-text-secondary">
                          {h.startLabel}–{h.endLabel} ·{" "}
                          {classification[h.type] ?? h.type}
                          {item?.status && item.status !== "none" && (
                            <> · 추가 분석 {statuses[item.status] ?? item.status}</>
                          )}
                        </span>
                      </span>
                      <span aria-hidden>{expanded ? "−" : "+"}</span>
                    </button>
                  </h4>
                  <button
                    type="button"
                    disabled={!effectiveCanSeek}
                    onClick={() => seekHighlight(h.startSeconds, h.version)}
                    aria-label={`${h.startLabel} 하이라이트 재생`}
                    className="min-h-10 md:min-h-8 inline-flex items-center shrink-0 rounded-md border border-accent/30 bg-accent/10 px-3 md:px-2.5 py-1 font-mono text-xs font-medium text-accent hover:bg-accent/20 focus-visible:outline-2 focus-visible:outline-accent disabled:opacity-40"
                  >
                    ▶ {h.startLabel}
                  </button>
                </div>
                <div
                  id={`${id}-highlight-${index}`}
                  hidden={!expanded}
                  className="min-w-0 border-t border-border p-4"
                >
                  <div className="grid min-w-0 gap-5 xl:grid-cols-2">
                    <section className="min-w-0">
                      <h5 className="mb-3 font-semibold">기존 관찰</h5>
                      <AnalysisMarkdown
                        text={h.reason ?? "기존 관찰 설명 없음"}
                        onSeek={inlineSeek}
                      />
                      {h.observations?.map((o, i) => (
                        <div key={i} className="mt-3">
                          <button
                            className={button}
                            disabled={!effectiveCanSeek}
                            onClick={() => seek(o.startSeconds)}
                          >
                            {o.startLabel}–{o.endLabel} 이동
                          </button>
                          <AnalysisMarkdown text={o.reason ?? ""} onSeek={inlineSeek} />
                        </div>
                      ))}
                    </section>
                    <section className="min-w-0">
                      <h5 className="mb-3 font-semibold">Agentic 추가 관찰</h5>
                      {item?.error && (
                        <p className="mb-3 text-sm text-warning">
                          {item.error}
                        </p>
                      )}
                      {observation ? (
                        <>
                          {item?.status !== "completed" && (
                            <p className="mb-3 text-xs text-text-secondary">
                              마지막 성공 결과
                            </p>
                          )}
                          <AdditionalObservation
                            observation={observation}
                            seek={seek}
                            canSeek={effectiveCanSeek}
                          />
                        </>
                      ) : (
                        <p className="text-sm text-text-secondary">
                          {item?.status
                            ? (statuses[item.status] ?? "추가 분석 진행 중")
                            : "상세 분석이 생략되었습니다."}
                        </p>
                      )}
                      {item?.metrics && (
                        <details className="mt-4 text-xs text-text-secondary">
                          <summary className="cursor-pointer">
                            처리 정보
                          </summary>
                          <p>
                            처리 시간 {item.metrics.elapsed_seconds?.toFixed(2)}
                            초 · 종료 {item.metrics.finish_reason || "미확인"}
                          </p>
                          <p>
                            세부 영상 탐색{" "}
                            {item.metrics.agentic_observed
                              ? "확인"
                              : "확인되지 않음"}
                          </p>
                          {Object.entries(item.metrics.usage ?? {}).map(
                            ([k, v]) => (
                              <p key={k}>
                                {k}: {v ?? "미제공"}
                              </p>
                            ),
                          )}
                        </details>
                      )}
                    </section>
                  </div>
                  {connected.length === 1 ? (
                    <section className="mt-6 border-t border-border pt-4">
                      <h5 className="mb-3 font-semibold">
                        관련 세그먼트 분석 · {connected[0].title}
                      </h5>
                      <AnalysisMarkdown text={connected[0].body} onSeek={inlineSeek} />
                    </section>
                  ) : (
                    <p className="mt-4 text-xs text-text-secondary">
                      명확히 연결되는 세그먼트 본문이 없습니다. 원문을
                      확인하세요.
                    </p>
                  )}
                  <button
                    className={`${button} mt-4`}
                    disabled={!effectiveCanSeek}
                    onClick={() => seekHighlight(h.startSeconds, h.version)}
                  >
                    이 구간으로 영상 이동
                  </button>
                </div>
              </article>
            );
          })}
        </div>
        {!highlights.length && (
          <p className="text-sm text-text-secondary">
            저장된 하이라이트가 없습니다.
          </p>
        )}
      </section>
      {mutation.isError && (
        <p role="alert" className="text-sm text-error">
          {mutation.error.message}
        </p>
      )}
      {(query.isError || pollingStopped) && (
        <p role="status" className="text-sm text-warning">
          {query.isError ? "추가 분석 상태를 불러오지 못했습니다." : "자동 상태 조회를 잠시 중단했습니다. 분석 작업은 서버에서 계속됩니다."}{" "}
          <button className={button} onClick={() => {
            resetHistoryPolling(client, key);
            void query.refetch();
          }}>
            다시 조회
          </button>
        </p>
      )}
      <AnalysisOriginal text={analysis.output} onSeek={inlineSeek} />
    </div>
  );
});
