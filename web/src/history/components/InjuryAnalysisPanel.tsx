import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { memo, useEffect, useRef } from "react";
import { historyApi, type AnalysisResult } from "../../api/history";
import { historyPollInterval, historyPollingStopped, resetHistoryPolling } from "../historyPolling";
import { AnalysisMarkdown } from "./AnalysisMarkdown";

const button =
  "min-h-9 rounded-lg border border-border px-3 py-1.5 text-sm font-medium text-accent hover:bg-accent/10 disabled:opacity-50";

export const InjuryAnalysisPanel = memo(function InjuryAnalysisPanel({
  analysis,
  onSeek,
}: {
  analysis: AnalysisResult;
  onSeek?: (seconds: number) => void;
}) {
  const { session_id: sessionId, profile_id: profileId } = analysis;
  const output = analysis.injury_output?.trim();
  const enabled = !analysis.archived_at && !analysis.automatic_processing_cancelled_at;
  const client = useQueryClient();
  const key = ["injury-status", sessionId, profileId];
  const query = useQuery({
    queryKey: key,
    queryFn: () => historyApi.getInjuryStatus(sessionId, profileId),
    enabled,
    retry: false,
    refetchInterval: (q) => {
      const run = q.state.data;
      const active = run?.status === "pending" || run?.status === "running";
      return historyPollInterval(q, enabled && active ? run.run_id : undefined, true);
    },
  });
  const resume = useMutation({
    mutationKey: key,
    mutationFn: (runId: string) => historyApi.resumeInjuryAnalysis(sessionId, profileId, runId),
    onSettled: () => {
      resetHistoryPolling(client, key);
      return client.invalidateQueries({ queryKey: key });
    },
  });

  const run = enabled ? query.data : undefined;
  const active = run?.status === "pending" || run?.status === "running";
  const failed = run?.status === "failed";
  const paused = active && historyPollingStopped(client, key, query.dataUpdatedAt);
  const readError = enabled && query.isError;
  // The status endpoint only reports availability. A retry can append to an existing result.
  const refreshOutput = useRef(!output);
  useEffect(() => {
    if (active || failed) refreshOutput.current = true;
    if (run?.status !== "completed" || !run.available || !refreshOutput.current) return;
    refreshOutput.current = false;
    void client.invalidateQueries({ queryKey: ["session-analysis", sessionId] });
    void client.invalidateQueries({ queryKey: ["analysis", sessionId] });
  }, [active, failed, run, client, sessionId]);

  if (!output && !active && !failed && !readError) return null;

  return (
    <section aria-label="부상 부위 분석" className="space-y-3 rounded-xl border border-border bg-bg-elevated p-4">
      <h2 className="text-sm font-semibold text-text-primary">부상 부위 분석</h2>
      {readError || paused ? (
        <div role="status" className="flex flex-wrap items-center justify-between gap-2 text-sm text-warning">
          <span>{readError ? "분석 상태를 불러오지 못했습니다." : "분석 상태 조회를 잠시 중단했습니다."}</span>
          <button
            type="button"
            className={button}
            disabled={query.isFetching}
            onClick={() => {
              resetHistoryPolling(client, key);
              void query.refetch();
            }}
          >
            다시 조회
          </button>
        </div>
      ) : failed ? (
        <div role="alert" className="flex flex-wrap items-center justify-between gap-2 text-sm text-warning">
          <span>
            {resume.isError && resume.variables === run.run_id
              ? "재시도를 요청하지 못했습니다."
              : "부상 부위 분석에 실패했습니다."}
          </span>
          {run.run_id && run.injuries.length > 0 && (
            <button
              type="button"
              className={button}
              disabled={resume.isPending || query.isFetching}
              onClick={() => {
                if (!client.isMutating({ mutationKey: key })) resume.mutate(run.run_id);
              }}
            >
              {resume.isPending ? "요청 중…" : "부상 분석 재시도"}
            </button>
          )}
        </div>
      ) : active && (
        <p role="status" className="text-sm text-text-secondary">
          {run.status === "pending" ? "분석 대기 중" : "분석 중"}
        </p>
      )}
      {output && (
        <details>
          <summary className="cursor-pointer text-sm text-text-secondary">
            {active || failed ? "이전 분석 결과 보기" : "분석 결과 보기"}
          </summary>
          <div className="mt-3">
            <AnalysisMarkdown text={output} onSeek={onSeek} />
          </div>
        </details>
      )}
    </section>
  );
});
