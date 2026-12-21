import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { memo, useEffect, useRef, useState } from "react";
import { historyApi, type AnalysisResult, type VideoKind } from "../../api/history";
import { historyPollInterval, historyPollingStopped, resetHistoryPolling } from "../historyPolling";

export interface GuidedVideoStatusProps {
  analysis: AnalysisResult;
  effectiveVideoKind?: VideoKind;
  onSelectKind?: (kind: "merged" | "hardsubbed") => void;
  onAvailabilityChange?: (available: boolean) => void;
}

export const GuidedVideoStatus = memo(function GuidedVideoStatus({
  analysis,
  effectiveVideoKind,
  onSelectKind,
  onAvailabilityChange,
}: GuidedVideoStatusProps) {
  const { session_id: sessionId, profile_id: profileId } = analysis;
  const enabled = !analysis.archived_at && !analysis.automatic_processing_cancelled_at;
  const client = useQueryClient();
  const key = ["hardsub-status", sessionId, profileId];
  const [enableTts, setEnableTts] = useState(false);
  const [downloadError, setDownloadError] = useState(false);
  const query = useQuery({
    queryKey: key,
    queryFn: () => historyApi.getHardsubStatus(sessionId, profileId),
    enabled,
    retry: false,
    refetchInterval: (q) => {
      const run = q.state.data;
      const active = run?.status === "pending" || run?.status === "running";
      return historyPollInterval(q, active ? run.run_id : undefined, true);
    },
  });
  const generate = useMutation({
    mutationFn: (withTts: boolean) => historyApi.generateHardsub(sessionId, profileId, withTts),
    onSettled: () => {
      resetHistoryPolling(client, key);
      return client.invalidateQueries({ queryKey: key });
    },
  });
  const download = useMutation({
    mutationFn: () => historyApi.getVideoDownloadUrl(sessionId, profileId, "hardsubbed"),
    onMutate: () => setDownloadError(false),
    onSuccess: (res) => {
      if (typeof document !== "undefined" && res?.download_url) {
        const link = document.createElement("a");
        link.href = res.download_url;
        link.download = res.filename || `${sessionId}_hardsubbed.mp4`;
        link.rel = "noopener noreferrer";
        document.body.appendChild(link);
        link.click();
        document.body.removeChild(link);
      }
    },
    onError: () => setDownloadError(true),
  });

  const run = query.data;
  const isAvailable = Boolean(run?.available ?? analysis.available_videos?.includes("hardsubbed"));
  const refreshVideo = useRef(!analysis.available_videos?.includes("hardsubbed"));

  useEffect(() => {
    if (!enabled) return;
    if (run) {
      onAvailabilityChange?.(Boolean(run.available));
    } else if (analysis.available_videos?.includes("hardsubbed")) {
      onAvailabilityChange?.(true);
    }
  }, [analysis.available_videos, enabled, onAvailabilityChange, run]);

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
  const button =
    "min-h-8 rounded border border-current px-2.5 py-1 text-xs font-medium hover:bg-bg-tertiary disabled:opacity-50";
  const secondaryButton =
    "min-h-8 rounded border border-border px-2.5 py-1 text-xs font-medium text-text-secondary hover:bg-bg-tertiary hover:text-text-primary disabled:opacity-50";
  const banner = "flex flex-wrap items-center justify-between gap-2 border-t border-border px-3 py-2 text-xs";

  if (query.isError || paused) {
    return (
      <div role="status" className={`${banner} text-warning`}>
        <span>
          {query.isError ? "자막 영상 상태를 불러오지 못했습니다." : "자막 영상 상태 조회를 잠시 중단했습니다."}
        </span>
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
    );
  }

  if (run?.status === "failed") {
    return (
      <div role="alert" className={`${banner} text-warning`}>
        <span>
          {generate.isError ? "자막 영상 재시도를 요청하지 못했습니다." : "자막 영상(Guided) 생성에 실패했습니다."}
        </span>
        <div className="flex flex-wrap items-center gap-2">
          {run.available && onSelectKind && effectiveVideoKind !== "hardsubbed" && (
            <button
              type="button"
              className={secondaryButton}
              onClick={() => onSelectKind("hardsubbed")}
            >
              기존 자막 영상 보기
            </button>
          )}
          <button
            type="button"
            className={button}
            disabled={generate.isPending || query.isFetching}
            onClick={() => generate.mutate(run.enable_tts)}
          >
            {generate.isPending ? "요청 중…" : "자막 영상 재시도"}
          </button>
        </div>
      </div>
    );
  }

  if (active) {
    return (
      <p role="status" className={`${banner} text-text-secondary`}>
        <span>
          {run.status === "pending" ? "자막 영상 생성 대기 중" : "자막 영상 생성 중"}
          {run.enable_tts ? " (TTS 포함)" : ""}
        </span>
      </p>
    );
  }

  if (isAvailable) {
    return (
      <div className={`${banner} text-text-secondary`}>
        <div className="flex flex-wrap items-center gap-2">
          {onSelectKind && (
            <button
              type="button"
              className={secondaryButton}
              onClick={() => onSelectKind(effectiveVideoKind === "hardsubbed" ? "merged" : "hardsubbed")}
            >
              {effectiveVideoKind === "hardsubbed" ? "원본 영상 보기" : "자막 영상 보기"}
            </button>
          )}
          <button
            type="button"
            className={secondaryButton}
            disabled={download.isPending}
            onClick={() => download.mutate()}
          >
            {download.isPending ? "다운로드 준비 중…" : "자막 영상 다운로드"}
          </button>
        </div>
        <details className="w-full sm:w-auto">
          <summary className="cursor-pointer text-xs text-text-muted hover:text-text-primary">
            다시 생성
          </summary>
          <div className="mt-2 flex flex-wrap items-center gap-2">
            <label className="inline-flex cursor-pointer items-center gap-1.5 text-xs text-text-secondary">
              <input
                type="checkbox"
                checked={enableTts}
                disabled={generate.isPending}
                onChange={(event) => setEnableTts(event.target.checked)}
                className="h-3.5 w-3.5 accent-accent"
              />
              음성 나레이션(TTS) 포함
            </label>
            <button
              type="button"
              className={secondaryButton}
              disabled={generate.isPending || query.isFetching}
              onClick={() => generate.mutate(enableTts)}
            >
              {generate.isPending ? "요청 중…" : "자막 영상 재생성"}
            </button>
          </div>
        </details>
        {(generate.isError || downloadError) && (
          <p role="alert" className="w-full text-xs text-warning">
            {generate.isError
              ? "자막 영상 재생성을 요청하지 못했습니다."
              : "자막 영상 다운로드 URL을 불러오지 못했습니다."}
          </p>
        )}
      </div>
    );
  }

  if (run?.status === "none" || run?.status === "skipped") {
    return (
      <div className={`${banner} text-text-secondary`}>
        <label className="inline-flex cursor-pointer items-center gap-1.5 text-xs text-text-secondary">
          <input
            type="checkbox"
            checked={enableTts}
            disabled={generate.isPending}
            onChange={(event) => setEnableTts(event.target.checked)}
            className="h-3.5 w-3.5 accent-accent"
          />
          음성 나레이션(TTS) 포함
        </label>
        <div className="flex flex-wrap items-center gap-2">
          {generate.isError && (
            <span role="alert" className="text-warning">
              자막 영상 생성을 요청하지 못했습니다.
            </span>
          )}
          <button
            type="button"
            className={secondaryButton}
            disabled={generate.isPending || query.isFetching}
            onClick={() => generate.mutate(enableTts)}
          >
            {generate.isPending ? "요청 중…" : "자막 영상 생성"}
          </button>
        </div>
      </div>
    );
  }

  return null;
});
