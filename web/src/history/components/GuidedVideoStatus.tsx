import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { memo, useEffect, useRef } from "react";
import { historyApi, type AnalysisResult } from "../../api/history";
import { historyPollInterval, historyPollingStopped, resetHistoryPolling } from "../historyPolling";

export const GuidedVideoStatus = memo(function GuidedVideoStatus({ analysis }: { analysis: AnalysisResult }) {
  const { session_id: sessionId, profile_id: profileId } = analysis;
  const enabled = !analysis.archived_at && !analysis.automatic_processing_cancelled_at;
  const client = useQueryClient();
  const key = ["hardsub-status", sessionId, profileId];
  const query = useQuery({
    queryKey: key,
    queryFn: () => historyApi.getHardsubStatus(sessionId, profileId),
    enabled,
    retry: false,
    refetchInterval: (q) => {
      const run = q.state.data;
      // Analysis can be published just before its automatic video job is queued.
      if (run?.status === "none" && !run.available &&
          Math.abs(q.state.dataUpdatedAt - Date.parse(analysis.updated_at)) < 30_000) {
        return historyPollInterval(q, "awaiting-dispatch", true, 1);
      }
      const active = run?.status === "pending" || run?.status === "running";
      return historyPollInterval(q, active ? run.run_id : undefined, true);
    },
  });
  const retry = useMutation({
    mutationFn: (enableTts: boolean) => historyApi.generateHardsub(sessionId, profileId, enableTts),
    onSettled: () => {
      resetHistoryPolling(client, key);
      return client.invalidateQueries({ queryKey: key });
    },
  });

  const run = query.data;
  const refreshVideo = useRef(!analysis.available_videos?.includes("hardsubbed"));
  useEffect(() => {
    if (!enabled || !run) return;
    if (run.status !== "completed") {
      // A failed regeneration may still have an older playable video.
      refreshVideo.current = true;
      return;
    }
    if (!run.available || !refreshVideo.current) return;
    refreshVideo.current = false;
    void client.invalidateQueries({ queryKey: ["video-url", sessionId, profileId, "hardsubbed"] });
    void client.invalidateQueries({ queryKey: ["analysis", sessionId] });
    void client.invalidateQueries({ queryKey: ["session-analysis", sessionId] });
  }, [client, enabled, profileId, run, sessionId]);

  if (!enabled) return null;
  const active = run?.status === "pending" || run?.status === "running";
  const paused = active && historyPollingStopped(client, key, query.dataUpdatedAt);
  const button = "rounded border border-current px-2.5 py-1 font-medium hover:bg-bg-tertiary disabled:opacity-50";
  const banner = "flex flex-wrap items-center justify-between gap-2 border-t border-border px-3 py-2 text-xs";
  if (query.isError || paused) {
    return <div role="status" className={`${banner} text-warning`}>
      {query.isError ? "자막 영상 상태를 불러오지 못했습니다." : "자막 영상 상태 조회를 잠시 중단했습니다."}
      <button type="button" className={button} disabled={query.isFetching} onClick={() => {
        resetHistoryPolling(client, key);
        void query.refetch();
      }}>다시 조회</button>
    </div>;
  }
  if (run?.status === "failed") {
    return <div role="alert" className={`${banner} text-warning`}>
      {retry.isError ? "자막 영상 재시도를 요청하지 못했습니다." : "자막 영상(Guided) 생성에 실패했습니다."}
      <button type="button" className={button} disabled={retry.isPending || query.isFetching}
        onClick={() => retry.mutate(run.enable_tts)}>
        {retry.isPending ? "요청 중…" : "자막 영상 재시도"}
      </button>
    </div>;
  }
  if (active) {
    return <p role="status" className={`${banner} text-text-secondary`}>
      {run.status === "pending" ? "자막 영상 생성 대기 중" : "자막 영상 생성 중"}
    </p>;
  }
  if (retry.isSuccess && run?.status === "completed" && run.available) {
    return <p role="status" className={`${banner} text-text-secondary`}>옵션에서 Guided 자막 영상을 재생할 수 있습니다.</p>;
  }
  return null;
});
