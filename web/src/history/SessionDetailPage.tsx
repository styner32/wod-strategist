import { SessionReviewWorkspace } from "./components/SessionReviewWorkspace";
import { ArchivedSessionContent } from "./components/ArchivedSessionContent";
import { HistoryArchiveAction } from "./components/HistoryArchiveAction";
import { historyLocation, historyStatusLabel } from "./historyArchive";
import { WODTrainingPanel } from "./components/WODTrainingPanel";
import { WorkoutProgressPanel } from "./components/WorkoutProgressPanel";
import { WorkoutShareDialog } from "./components/WorkoutShareDialog";
import { AnalysisOverview } from "./components/AnalysisOverview";
import { OnDeviceAiPanel } from "./components/OnDeviceAiPanel";
import { H10MemoryPanel } from "./components/H10MemoryPanel";
import { ActivitySummaryPanel } from "./components/ActivitySummaryPanel";
import { HeartRateSummaryPanel } from "./components/HeartRateSummaryPanel";
import { SensorTimelinePanel } from "./components/SensorTimelinePanel";
import { onDeviceAiApi } from "../api/onDeviceAi";
import { H10_MEMORY_FILENAME } from "./h10MemoryRecord";
import {
  useMutation,
  useQueries,
  useQuery,
  useQueryClient,
} from "@tanstack/react-query";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { historyPollInterval, historyPollingStopped, resetHistoryPolling } from "./historyPolling";
import { refreshSensorVideoMetadata, type SensorMetadataRefresh } from "./sensorTimelineRecovery";
import { Link, useParams, useSearchParams } from "react-router-dom";
import { ApiError } from "../api/client";
import {
  historyApi,
  type AnalysisFeedback,
  type AnalysisResult,
  type ChunkAnalysisResult,
  type ChunkReanalysisRun,
  type FeedbackCorrection,
  type FeedbackListResponse,
  type ReanalysisListResponse,
  type ReanalysisStatus,
  type StretchRecommendation,
  type VideoKind,
} from "../api/history";
import {
  buildStretchLookup,
  normalizeStretchKey,
  stretchesApi,
} from "../api/stretches";
import { useAuth } from "../auth/useAuth";
import { ChunkInspector } from "./components/ChunkInspector";
import { ChunkMetricsChart } from "./components/ChunkMetricsChart";
import {
  FeedbackDialog,
  type FeedbackDialogValue,
} from "./components/FeedbackDialog";
import { GuidanceTimeline } from "./components/GuidanceTimeline";

import { formatDurationMs, SessionCostCard } from "./components/SessionCostCard";
import { SessionReanalysisPanel } from "./components/SessionReanalysisPanel";
import { VideoTransportBar } from "./components/VideoTransportBar";
import { TrackingBoxOverlay } from "./components/TrackingBoxOverlay";
import { WorkoutFatiguePanel } from "./components/WorkoutFatiguePanel";
import { getHighlightSeekTime, parseHighlightSegments } from "./highlights";
import { sensorTimelinePollInterval, sensorTimelineQueryKey } from "./timelineUtils";
import { useSignedVideoUrl } from "./useSignedVideoUrl";

function formatDate(dateStr: string) {
  return new Date(dateStr).toLocaleDateString("en-US", {
    year: "numeric",
    month: "long",
    day: "numeric",
    hour: "2-digit",
    minute: "2-digit",
  });
}

const VIDEO_KIND_LABELS: Record<
  VideoKind,
  { label: string; icon: string; desc: string }
> = {
  merged: { label: "Original", icon: "📹", desc: "Raw workout video" },
  hardsubbed: { label: "Guided", icon: "📝", desc: "With AI coaching overlay" },
  encoded: { label: "Encoded", icon: "🎬", desc: "Compressed version" },
};

const VIDEO_KINDS: VideoKind[] = ["merged", "hardsubbed", "encoded"];

async function loadTargetVideo(
  sessionId: string,
  profileId: number,
  selectedKind?: VideoKind,
) {
  const kinds: VideoKind[] = selectedKind
    ? [selectedKind]
    : ["merged", "encoded"];
  let unavailableError: ApiError | undefined;

  for (const kind of kinds) {
    try {
      return await historyApi.getVideoDownloadUrl(sessionId, profileId, kind);
    } catch (error) {
      if (error instanceof ApiError && error.status === 404) {
        unavailableError = error;
        continue;
      }
      throw error;
    }
  }

  throw unavailableError ?? new Error("Video not available");
}

const BULK_REANALYSIS_LIMIT = 20;

interface BulkReanalysisFailure {
  chunkId: number;
  message: string;
}

interface BulkQueuedRun {
  chunkId: number;
  runId: number;
  taskId: string;
  status: ReanalysisStatus;
}

interface BulkReanalysisResult {
  requestedChunkIds: number[];
  queuedRuns: BulkQueuedRun[];
  failures: BulkReanalysisFailure[];
}

interface FeedbackDialogState {
  targetType: "session" | "chunk";
  chunk?: ChunkAnalysisResult;
  existing?: AnalysisFeedback;
  preset?: FeedbackCorrection;
  reanalysisRunId?: number;
}

function normalizeFeedback(response?: FeedbackListResponse) {
  if (!response) return [];
  if (Array.isArray(response)) {
    return response.filter(
      (feedback) => !feedback.retracted && !feedback.retracted_at,
    );
  }
  return response.current ?? [];
}

function normalizeRuns(response?: ReanalysisListResponse) {
  if (!response) return [];
  return Array.isArray(response) ? response : response.runs;
}

function feedbackChunkId(feedback: AnalysisFeedback) {
  return feedback.chunk_id ?? feedback.target_id ?? undefined;
}

function feedbackError(error: unknown) {
  return error instanceof Error ? error.message : "Unable to save feedback.";
}

function isTerminalChunkReanalysisStatus(status?: ReanalysisStatus) {
  return status != null && status !== "QUEUED" && status !== "RUNNING";
}

function analysisInProgress(analysis?: AnalysisResult | null) {
  return !!analysis && !analysis.archived_at && !analysis.automatic_processing_cancelled_at &&
    ["PROCESSING", "PENDING", "MERGING", "UPLOADED"].includes(analysis.status.toUpperCase());
}

function orderChunksForTimeline(chunks: ChunkAnalysisResult[]) {
  return [...chunks].sort((a, b) => {
    const aStart = a.media_start_secs ?? null;
    const bStart = b.media_start_secs ?? null;
    if (aStart == null) return bStart == null ? a.id - b.id : 1;
    if (bStart == null) return -1;
    return aStart - bStart;
  });
}

const SESSION_REVIEW_PANEL_IDS = new Set([
  "summary",
  "performance",
  "timeline",
  "guidance",
  "details",
  "device",
]);

export function resolveInitialSessionTab(tabParam?: string | null): string {
  const normalized = tabParam?.trim().toLowerCase();
  return normalized && SESSION_REVIEW_PANEL_IDS.has(normalized)
    ? normalized
    : "summary";
}

export function SessionDetailPage() {
  const { sessionId } = useParams<{ sessionId: string }>();
  const [searchParams] = useSearchParams();
  const requestedTab = searchParams.get("tab");
  const searchProfileId = searchParams.get("profile_id")
    ? Number(searchParams.get("profile_id"))
    : undefined;
  const { user } = useAuth();
  const queryClient = useQueryClient();

  const videoRef = useRef<HTMLVideoElement>(null);
  const inspectorRef = useRef<HTMLDivElement>(null);
  const sensorPollingBudget = useRef({ sessionKey: "", startedAtMs: 0 });
  const sensorMetadataRefresh = useRef<SensorMetadataRefresh>({});
  const [currentTime, setCurrentTime] = useState(0);
  const [duration, setDuration] = useState<number>();
  const [isPaused, setIsPaused] = useState(true);
  const [playbackRate, setPlaybackRate] = useState(1);
  const [activePanelId, setActivePanelId] = useState(() =>
    resolveInitialSessionTab(requestedTab),
  );
  useEffect(() => {
    if (requestedTab) {
      setActivePanelId(resolveInitialSessionTab(requestedTab));
    }
  }, [sessionId, requestedTab]);
  const [selectedKind, setSelectedKind] = useState<VideoKind>();


  const [selectedChunkId, setSelectedChunkId] = useState<number>();
  const [selectedReanalysisChunkIds, setSelectedReanalysisChunkIds] = useState<
    Set<number>
  >(() => new Set());
  const [bulkReanalysisResult, setBulkReanalysisResult] =
    useState<BulkReanalysisResult>();
  const [dialog, setDialog] = useState<FeedbackDialogState>();
  const closeFeedbackDialog = useCallback(() => setDialog(undefined), []);

  const { data: dbCatalog = [] } = useQuery({
    queryKey: ["stretches"],
    queryFn: stretchesApi.list,
    staleTime: 10 * 60 * 1000,
  });

  const stretchLookup = useMemo(
    () => buildStretchLookup(dbCatalog),
    [dbCatalog],
  );

  const { data: analyses, isLoading: analysisLoading } = useQuery({
    queryKey: ["analysis", sessionId],
    queryFn: () => historyApi.getAnalysis(sessionId!),
    enabled: !!sessionId,
  });

  const { data: sessionAnalysis, isLoading: sessionAnalysisLoading } = useQuery(
    {
      queryKey: ["session-analysis", sessionId],
      queryFn: () => historyApi.getSessionAnalysis(sessionId!),
      enabled: !!sessionId,
      retry: false,
      refetchInterval: (query) => {
        const current = query.state.data?.analysis ?? analyses?.[0];
        return historyPollInterval(query, analysisInProgress(current) ? current?.status : undefined, true);
      },
    },
  );

  const analysis = sessionAnalysis?.analysis ?? analyses?.[0];
  const isArchived = Boolean(analysis?.archived_at);
  const wodDescription =
    analysis?.wod_description?.trim() ||
    sessionAnalysis?.wod_description?.trim() ||
    analyses?.[0]?.wod_description?.trim() ||
    "";
  const openWodDescriptionEditor = useCallback(() => {
    setActivePanelId("details");
    window.setTimeout(() => {
      const el = document.getElementById("session-reanalysis-panel");
      if (el) {
        el.scrollIntoView({ behavior: "smooth", block: "nearest" });
      }
    }, 0);
  }, []);
  const isAnalysisInProgress = analysisInProgress(analysis);

  const [nowMs, setNowMs] = useState(() => Date.now());
  useEffect(() => {
    if (!isAnalysisInProgress) return;
    setNowMs(Date.now());
    const id = window.setInterval(() => setNowMs(Date.now()), 1000);
    return () => window.clearInterval(id);
  }, [isAnalysisInProgress]);

  const analysisWallClockMs = useMemo(() => {
    if (!analysis?.created_at) return null;
    const startMs = Date.parse(analysis.created_at);
    if (!Number.isFinite(startMs)) return null;
    const endMs = isAnalysisInProgress
      ? nowMs
      : analysis.updated_at
        ? Date.parse(analysis.updated_at)
        : NaN;
    if (!Number.isFinite(endMs) || endMs <= startMs) return null;
    return endMs - startMs;
  }, [analysis?.created_at, analysis?.updated_at, isAnalysisInProgress, nowMs]);

  const stretchRecommendations = useMemo<StretchRecommendation[]>(() => {
    if (!analysis?.stretch_recommendations) return [];
    try {
      const parsed =
        typeof analysis.stretch_recommendations === "string"
          ? JSON.parse(analysis.stretch_recommendations)
          : analysis.stretch_recommendations;
      return Array.isArray(parsed) ? parsed : [];
    } catch {
      return [];
    }
  }, [analysis?.stretch_recommendations]);

  const { data: legacyChunks, isLoading: legacyChunksLoading } = useQuery({
    queryKey: ["chunks", sessionId],
    queryFn: () => historyApi.getChunkAnalysis(sessionId!),
    enabled: !!sessionId,
  });

  const chunks = useMemo(() => {
    const byId = new Map<number, ChunkAnalysisResult>();
    for (const chunk of legacyChunks ?? []) byId.set(chunk.id, chunk);
    for (const chunk of sessionAnalysis?.chunks ?? []) {
      byId.set(chunk.id, { ...byId.get(chunk.id), ...chunk });
    }
    return [...byId.values()];
  }, [legacyChunks, sessionAnalysis?.chunks]);
  const timelineOrderedChunks = useMemo(
    () => orderChunksForTimeline(chunks),
    [chunks],
  );
  const isMetadataLoading =
    (sessionAnalysisLoading || analysisLoading) && legacyChunksLoading;
  const profileId =
    searchProfileId ??
    analysis?.profile_id ??
    chunks[0]?.profile_id ??
    (!isMetadataLoading ? user?.profiles?.[0]?.id : undefined);

  const { data: feedbackResponse } = useQuery({
    queryKey: ["session-feedback", sessionId],
    queryFn: () => historyApi.listFeedback(sessionId!),
    enabled: !!sessionId,
    retry: false,
  });

  const { data: movementSuggestions = [] } = useQuery({
    queryKey: ["movement-suggestions"],
    queryFn: historyApi.getMovementSuggestions,
    retry: false,
  });

  const { data: relatedWodsData } = useQuery({
    queryKey: ["related-wods", sessionId, profileId],
    queryFn: () => historyApi.getRelatedWods(sessionId!, profileId!),
    enabled: !!sessionId && !!profileId && analysis?.status === "COMPLETED",
    retry: false,
  });

  const currentFeedback = useMemo(() => {
    if (feedbackResponse !== undefined)
      return normalizeFeedback(feedbackResponse);
    return (sessionAnalysis?.feedback ?? []).filter(
      (feedback) => !feedback.retracted && !feedback.retracted_at,
    );
  }, [feedbackResponse, sessionAnalysis?.feedback]);

  const feedbackByChunk = useMemo(() => {
    const result = new Map<number, AnalysisFeedback>();
    for (const feedback of currentFeedback) {
      if (feedback.target_type !== "chunk") continue;
      const chunkId = feedbackChunkId(feedback);
      if (chunkId == null) continue;
      const current = result.get(chunkId);
      if (
        !current ||
        Date.parse(feedback.created_at) >= Date.parse(current.created_at)
      ) {
        result.set(chunkId, feedback);
      }
    }
    return result;
  }, [currentFeedback]);

  const sessionFeedback = currentFeedback.find(
    (feedback) =>
      feedback.target_type === "session" &&
      feedback.category === "session_accuracy",
  );
  const hasChunkCorrections = feedbackByChunk.size > 0;
  const selectedChunk =
    chunks.find((chunk) => chunk.id === selectedChunkId) ?? chunks[0];

  const { data: runResponse, isLoading: runsLoading, dataUpdatedAt: runsUpdatedAt } = useQuery({
    queryKey: ["chunk-reanalyses", sessionId, selectedChunk?.id],
    queryFn: () =>
      historyApi.listChunkReanalyses(sessionId!, selectedChunk!.id),
    enabled: !!sessionId && !!selectedChunk,
    retry: false,
    refetchInterval: (query) => {
      if (isArchived) return false;
      const runs = normalizeRuns(
        query.state.data as ReanalysisListResponse | undefined,
      );
      const pending = runs.filter((run) => run.status === "QUEUED" || run.status === "RUNNING")
        .map((run) => run.id ?? run.run_id).sort((a, b) => (a ?? 0) - (b ?? 0));
      return historyPollInterval(query, pending.length ? JSON.stringify(pending) : undefined);
    },
  });
  const runs = normalizeRuns(runResponse);
  const selectedChunksForReanalysis = useMemo(
    () =>
      timelineOrderedChunks.filter((chunk) =>
        selectedReanalysisChunkIds.has(chunk.id),
      ),
    [timelineOrderedChunks, selectedReanalysisChunkIds],
  );

  const invalidateFeedback = async () => {
    await Promise.all([
      queryClient.invalidateQueries({
        queryKey: ["session-feedback", sessionId],
      }),
      queryClient.invalidateQueries({
        queryKey: ["session-analysis", sessionId],
      }),
    ]);
  };

  const feedbackMutation = useMutation({
    mutationFn: async ({
      state,
      value,
    }: {
      state: FeedbackDialogState;
      value: FeedbackDialogValue;
    }) => {
      if (state.existing) {
        return historyApi.updateFeedback(sessionId!, state.existing.id, {
          client_request_id: crypto.randomUUID(),
          expected_revision: state.existing.revision,
          category: value.category,
          correction: value.correction,
          note: value.note || undefined,
          consent_to_improve: value.consent_to_improve,
          reanalysis_run_id: state.reanalysisRunId,
        });
      }
      return historyApi.createFeedback(sessionId!, {
        client_request_id: crypto.randomUUID(),
        target_type: state.targetType,
        chunk_id: state.chunk?.id,
        category: value.category,
        correction: value.correction,
        note: value.note || undefined,
        consent_to_improve: value.consent_to_improve,
        reanalysis_run_id: state.reanalysisRunId,
      });
    },
    onSuccess: invalidateFeedback,
  });

  const undoFeedbackMutation = useMutation({
    mutationFn: (feedback: AnalysisFeedback) =>
      historyApi.deleteFeedback(
        sessionId!,
        feedback.id,
        feedback.revision,
        crypto.randomUUID(),
      ),
    onSuccess: invalidateFeedback,
  });

  const reanalysisMutation = useMutation({
    mutationFn: (chunk: ChunkAnalysisResult) =>
      historyApi.createChunkReanalysis(
        sessionId!,
        chunk.id,
        crypto.randomUUID(),
      ),
    onSuccess: async (_result, chunk) => {
      resetHistoryPolling(queryClient, ["chunk-reanalyses", sessionId, chunk.id]);
      await queryClient.invalidateQueries({
        queryKey: ["chunk-reanalyses", sessionId, chunk.id],
      });
    },
  });

  const bulkReanalysisMutation = useMutation({
    mutationFn: async (
      selectedChunks: ChunkAnalysisResult[],
    ): Promise<BulkReanalysisResult> => {
      const requestedChunkIds = selectedChunks.map((chunk) => chunk.id);
      const queuedRuns: BulkQueuedRun[] = [];
      const failures: BulkReanalysisFailure[] = [];

      try {
        const batchResponse = await historyApi.createBatchChunkReanalysis(
          sessionId!,
          requestedChunkIds,
          crypto.randomUUID(),
          undefined,
          true,
        );
        for (const item of batchResponse.queued_runs ?? []) {
          queuedRuns.push({
            chunkId: item.chunk_id,
            runId: item.run_id,
            taskId: item.task_id,
            status: item.status,
          });
        }
        for (const item of batchResponse.failures ?? []) {
          failures.push({
            chunkId: item.chunk_id,
            message: item.error,
          });
        }
        return { requestedChunkIds, queuedRuns, failures };
      } catch {
        // Fallback to sequential per-chunk requests if batch endpoint is unavailable.
      }

      for (const [index, chunk] of selectedChunks.entries()) {
        try {
          const response = await historyApi.createChunkReanalysis(
            sessionId!,
            chunk.id,
            crypto.randomUUID(),
          );
          queuedRuns.push({
            chunkId: chunk.id,
            runId: response.run_id,
            taskId: response.task_id,
            status: response.status,
          });
        } catch (error) {
          const message =
            error instanceof Error ? error.message : "Request failed.";
          failures.push({
            chunkId: chunk.id,
            message,
          });

          if (
            error instanceof ApiError &&
            (error.status === 429 || error.status === 503)
          ) {
            for (const notAttempted of selectedChunks.slice(index + 1)) {
              failures.push({
                chunkId: notAttempted.id,
                message: `Not attempted: ${message}`,
              });
            }
            break;
          }
        }
      }

      return { requestedChunkIds, queuedRuns, failures };
    },
    onSuccess: async (result) => {
      resetHistoryPolling(queryClient, ["chunk-reanalyses", sessionId]);
      await Promise.all(
        result.requestedChunkIds.map((chunkId) =>
          queryClient.invalidateQueries({
            queryKey: ["chunk-reanalyses", sessionId, chunkId],
          }),
        ),
      );
      setBulkReanalysisResult(result);
      setSelectedReanalysisChunkIds(
        new Set(result.failures.map((failure) => failure.chunkId)),
      );
    },
  });

  const reprocessSensorMutation = useMutation({
    mutationFn: (target: { sessionId: string; profileId: number }) =>
      historyApi.reprocessSensor(target.sessionId, target.profileId),
    onSettled: async (_result, _error, { sessionId, profileId }) => {
      const sessionKey = `${sessionId}:${profileId}`;
      if (sensorPollingBudget.current.sessionKey === sessionKey) {
        sensorPollingBudget.current.startedAtMs = Date.now();
      }
      await Promise.allSettled([
        queryClient.invalidateQueries({
          queryKey: ["sensor-timeline", sessionId, profileId],
        }),
        queryClient.invalidateQueries({
          queryKey: ["session-analysis", sessionId],
        }),
      ]);
    },
  });

  const bulkRunQueries = useQueries({
    queries: (bulkReanalysisResult?.queuedRuns ?? []).map((run) => ({
      queryKey: ["chunk-reanalysis", sessionId, run.chunkId, run.runId],
      queryFn: () =>
        historyApi.getChunkReanalysis(sessionId!, run.chunkId, run.runId),
      enabled: !!sessionId,
      retry: false,
      refetchInterval: (query: {
        state: {
          data?: ChunkReanalysisRun;
          error?: any;
          dataUpdateCount: number;
        };
      }) => {
        if (isArchived) return false;
        const status = query.state.data?.status ?? run.status;
        return historyPollInterval(query, !isTerminalChunkReanalysisStatus(status) ? String(run.runId) : undefined);
      },
    })),
  });

  const chunkPollingStopped = historyPollingStopped(
    queryClient, ["chunk-reanalyses", sessionId, selectedChunk?.id], runsUpdatedAt,
  ) || (bulkReanalysisResult?.queuedRuns ?? []).some((run, index) => historyPollingStopped(
    queryClient, ["chunk-reanalysis", sessionId, run.chunkId, run.runId], bulkRunQueries[index]?.dataUpdatedAt ?? 0,
  ));
  const resumeChunkPolling = () => {
    const keys = [["chunk-reanalyses", sessionId], ["chunk-reanalysis", sessionId]];
    for (const key of keys) resetHistoryPolling(queryClient, key);
    void Promise.all(keys.map((key) => queryClient.refetchQueries({ queryKey: key, type: "active" })));
  };

  const trackedBulkRuns = (bulkReanalysisResult?.queuedRuns ?? []).map(
    (run, index) => ({
      ...run,
      detail: bulkRunQueries[index]?.data,
      pollingError: bulkRunQueries[index]?.isError ?? false,
    }),
  );
  const bulkRunStatusByChunk = new Map<number, string>();
  for (const run of trackedBulkRuns) {
    bulkRunStatusByChunk.set(
      run.chunkId,
      run.pollingError
        ? "STATUS UNAVAILABLE"
        : (run.detail?.status ?? run.status),
    );
  }
  for (const failure of bulkReanalysisResult?.failures ?? []) {
    bulkRunStatusByChunk.set(
      failure.chunkId,
      failure.message.startsWith("Not attempted:")
        ? "NOT ATTEMPTED"
        : "REQUEST FAILED",
    );
  }
  const terminalBulkRunCount = trackedBulkRuns.filter((run) =>
    isTerminalChunkReanalysisStatus(run.detail?.status ?? run.status),
  ).length;
  const bulkChunkRunsReady =
    bulkReanalysisResult != null &&
    bulkReanalysisResult.failures.length === 0 &&
    trackedBulkRuns.length > 0 &&
    terminalBulkRunCount === trackedBulkRuns.length &&
    trackedBulkRuns.every((run) => !run.pollingError);
  const unconfirmedBulkCandidateCount = trackedBulkRuns.filter(
    (run) =>
      (run.detail?.status ?? run.status) === "COMPLETED" &&
      !currentFeedback.some(
        (feedback) => feedback.reanalysis_run_id === run.runId,
      ),
  ).length;
  const chunkBatchReadyForSessionReanalysis =
    bulkReanalysisResult == null || bulkChunkRunsReady;
  const chunkBatchBlockedReason = bulkReanalysisMutation.isPending
    ? "Wait for the selected chunk re-analysis requests to finish queueing."
    : bulkReanalysisResult?.failures.length
      ? "Resolve or remove the chunk requests that were not queued before re-analyzing the whole workout."
      : trackedBulkRuns.some((run) => run.pollingError)
        ? "A chunk attempt status could not be refreshed. Retry when its status is available."
        : bulkReanalysisResult && !bulkChunkRunsReady
          ? `Wait for all chunk attempts to finish (${terminalBulkRunCount}/${trackedBulkRuns.length} terminal).`
          : undefined;

  const openCorrection = (chunk: ChunkAnalysisResult) => {
    feedbackMutation.reset();
    undoFeedbackMutation.reset();
    setDialog({
      targetType: "chunk",
      chunk,
      existing: feedbackByChunk.get(chunk.id),
    });
  };

  const openSessionMistake = () => {
    feedbackMutation.reset();
    undoFeedbackMutation.reset();
    setDialog({ targetType: "session", existing: sessionFeedback });
  };

  const submitFeedback = async (value: FeedbackDialogValue) => {
    if (!dialog) return;
    await feedbackMutation.mutateAsync({ state: dialog, value });
    setDialog(undefined);
  };

  const undoFeedback = async (feedback: AnalysisFeedback) => {
    if (
      !window.confirm(
        "Undo this correction? The original analysis will remain unchanged.",
      )
    )
      return;
    try {
      await undoFeedbackMutation.mutateAsync(feedback);
      setDialog(undefined);
    } catch {
      // Mutation state keeps the error visible in the current surface.
    }
  };

  const markSessionAccurate = async () => {
    feedbackMutation.reset();
    try {
      await feedbackMutation.mutateAsync({
        state: { targetType: "session", existing: sessionFeedback },
        value: {
          category: "session_accuracy",
          correction: { accurate: true },
          note: "",
          consent_to_improve: sessionFeedback?.consent_to_improve ?? false,
        },
      });
    } catch {
      // Mutation state renders the request error next to the session controls.
    }
  };

  const showInspector = (chunk: ChunkAnalysisResult) => {
    setSelectedChunkId(chunk.id);
    setActivePanelId("guidance");
    window.setTimeout(() => {
      inspectorRef.current?.scrollIntoView({
        behavior: "smooth",
        block: "nearest",
      });
    }, 0);
  };

  const requestReanalysis = (chunk: ChunkAnalysisResult) => {
    showInspector(chunk);
    const confirmed = window.confirm(
      "Re-analyze this exact video interval with the current AI analyzer? This incurs an AI call and will not change the original result.",
    );
    if (confirmed) reanalysisMutation.mutate(chunk);
  };

  const toggleReanalysisSelection = (chunkId: number) => {
    if (bulkReanalysisMutation.isPending || reanalysisMutation.isPending)
      return;
    setBulkReanalysisResult(undefined);
    setSelectedReanalysisChunkIds((current) => {
      const next = new Set(current);
      if (next.has(chunkId)) {
        next.delete(chunkId);
      } else if (next.size < BULK_REANALYSIS_LIMIT) {
        next.add(chunkId);
      }
      return next;
    });
  };

  const selectAllChunksForReanalysis = () => {
    setBulkReanalysisResult(undefined);
    setSelectedReanalysisChunkIds(
      new Set(
        timelineOrderedChunks
          .slice(0, BULK_REANALYSIS_LIMIT)
          .map((chunk) => chunk.id),
      ),
    );
  };

  const clearReanalysisSelection = () => {
    setBulkReanalysisResult(undefined);
    setSelectedReanalysisChunkIds(new Set());
  };

  const requestBulkReanalysis = () => {
    if (selectedChunksForReanalysis.length === 0) return;
    const count = selectedChunksForReanalysis.length;
    const confirmed = window.confirm(
      `Queue exact-interval re-analysis for ${count} selected ${count === 1 ? "chunk" : "chunks"}? ` +
        `This makes ${count} separate AI ${count === 1 ? "call" : "calls"}, counts toward the rolling quota, and will not change the original results.`,
    );
    if (!confirmed) return;

    setBulkReanalysisResult(undefined);
    bulkReanalysisMutation.mutate(selectedChunksForReanalysis);
  };

  const openCandidateCorrection = (
    chunk: ChunkAnalysisResult,
    correction: FeedbackCorrection,
    reanalysisRunId: number,
  ) => {
    feedbackMutation.reset();
    setDialog({
      targetType: "chunk",
      chunk,
      existing: feedbackByChunk.get(chunk.id),
      preset: correction,
      reanalysisRunId,
    });
  };

  const {
    data: videoUrl,
    dataUpdatedAt: videoUrlUpdatedAt,
    error: videoError,
    isLoading: videoLoading,
    isFetching: videoFetching,
    refetch: refetchVideoUrl,
  } = useQuery({
    queryKey: ["video-url", sessionId, profileId, selectedKind ?? "default"],
    queryFn: () => loadTargetVideo(sessionId!, profileId!, selectedKind),
    enabled: !!sessionId && !!profileId,
    staleTime: 10 * 60 * 1000, // 10 min (signed URLs expire)
    retry: false,
  });
  const effectiveVideoKind = selectedKind ?? videoUrl?.kind ?? "merged";
  const activeVideoSessionKey = `${sessionId ?? ""}:${effectiveVideoKind}`;
  const refetchSignedVideoUrl = useCallback(async () => {
    const result = await refetchVideoUrl();
    if (result.isError) throw result.error;
    return result.data?.download_url;
  }, [refetchVideoUrl]);
  const {
    playbackError: videoPlaybackError,
    pendingRestoreRef: pendingVideoRestoreRef,
    wantPlayingRef,
    needsReload: videoNeedsReload,
    reload: reloadVideo,
    handleError: handleVideoError,
    handlePlay: markVideoPlaying,
    handlePause: markVideoPaused,
    takeRestore: takeVideoRestore,
  } = useSignedVideoUrl({
    videoRef,
    sourceKey: activeVideoSessionKey,
    url: videoUrl?.download_url,
    expiresAt: videoUrl?.expires_at,
    fetchedAtMs: videoUrlUpdatedAt,
    fetching: videoFetching,
    refetchUrl: refetchSignedVideoUrl,
    fallbackTime: currentTime,
  });

  const {
    data: sensorTimelineResponse,
    isLoading: sensorTimelineLoading,
    isError: sensorTimelineFailed,
    refetch: refetchSensorTimeline,
  } =
    useQuery({
      queryKey: sensorTimelineQueryKey(
        sessionId,
        profileId,
        [...(legacyChunks ?? []), ...(sessionAnalysis?.chunks ?? [])],
        videoUrl?.kind === "merged" && !!videoUrl.download_url,
      ),
      queryFn: async () => {
        const sessionKey = `${sessionId}:${profileId}`;
        if (sensorPollingBudget.current.sessionKey !== sessionKey) {
          sensorPollingBudget.current = { sessionKey, startedAtMs: Date.now() };
        }
        const data = await historyApi.getSensorTimeline(sessionId!, profileId!);
        if (sensorPollingBudget.current.sessionKey === sessionKey) {
          await refreshSensorVideoMetadata(queryClient, data, sessionId!, profileId!, sensorMetadataRefresh.current)
            .catch(() => {}); // Metadata queries retain their own errors and retry state.
        }
        const startedAt = sensorPollingBudget.current.startedAtMs || Date.now();
        const elapsedMs = Date.now() - startedAt;
        if (
          sensorPollingBudget.current.sessionKey === sessionKey &&
          data.status !== "pending" &&
          sensorTimelinePollInterval(data, !!videoUrl?.download_url, elapsedMs, false) !== false
        ) {
          if (!videoUrl?.download_url) {
            await queryClient.refetchQueries(
              { queryKey: ["video-url", sessionId, profileId], type: "active" },
              { cancelRefetch: false },
            );
          }
        }
        return data;
      },
      enabled: !!sessionId && !!profileId,
      refetchInterval: (query) => {
        if (isArchived) return false;
        const startedAt = sensorPollingBudget.current.startedAtMs || Date.now();
        const metadataFailed = sensorMetadataRefresh.current.sessionKey === `${sessionId}:${profileId}`
          && sensorMetadataRefresh.current.failed;
        return sensorTimelinePollInterval(
          query.state.data,
          !!videoUrl?.download_url && !metadataFailed,
          Date.now() - startedAt,
          query.state.status === "error",
        );
      },
      retry: false,
    });

  const timelineStatus = sensorTimelineResponse?.status;
  useEffect(() => {
    if (sessionId && ["UPLOADING", "PENDING", "RUNNING"].includes(analysis?.sensor_state ?? "") &&
      timelineStatus && ["completed", "limited", "failed", "unavailable"].includes(timelineStatus)) {
      void queryClient.invalidateQueries({ queryKey: ["session-analysis", sessionId] });
    }
  }, [sessionId, analysis?.sensor_state, timelineStatus, queryClient]);

  const reprocessingThisSession = reprocessSensorMutation.variables?.sessionId === sessionId &&
    reprocessSensorMutation.variables?.profileId === profileId;

  const { data: h10MemoryData } = useQuery({
    queryKey: ["h10-memory", profileId, sessionId],
    queryFn: async () => {
      try {
        return await onDeviceAiApi.read(sessionId!, profileId!, H10_MEMORY_FILENAME);
      } catch (err: any) {
        if (err?.status === 404 || err?.response?.status === 404) {
          return null;
        }
        throw err;
      }
    },
    enabled: Boolean(sessionId && profileId && analysis),
    retry: false,
    staleTime: 10_000,
    refetchInterval: (query) => {
      if (isArchived) return false;
      if (!query.state.data && sensorTimelineResponse?.status === "pending") {
        return 5000;
      }
      return false;
    },
  });

  const highlights = useMemo(
    () => parseHighlightSegments(analysis?.highlight_segments),
    [analysis?.highlight_segments],
  );

  // Track video playback position and state without ever writing currentTime
  const handleTimeUpdate = useCallback(() => {
    const video = videoRef.current;
    if (!video) return;
    if (
      pendingVideoRestoreRef.current != null &&
      video.readyState < 1 &&
      video.currentTime === 0
    ) {
      return;
    }
    setCurrentTime(video.currentTime);
    if (Number.isFinite(video.duration) && video.duration > 0) {
      setDuration(video.duration);
    }
    setIsPaused(video.paused);
    setPlaybackRate(video.playbackRate || 1);
  }, [pendingVideoRestoreRef]);

  const handleLoadedMetadata = useCallback(() => {
    const video = videoRef.current;
    if (!video) return;
    const restore = takeVideoRestore();
    if (restore) {
      if (Number.isFinite(restore.playbackRate) && restore.playbackRate > 0) {
        video.playbackRate = restore.playbackRate;
      }
      if (
        Number.isFinite(restore.currentTime) &&
        restore.currentTime > 0.05 &&
        (!Number.isFinite(video.duration) || restore.currentTime < video.duration)
      ) {
        video.currentTime = restore.currentTime;
      }
      if (restore.wasPlaying) {
        video.play().catch(() => {});
      }
    }
    handleTimeUpdate();
  }, [handleTimeUpdate, takeVideoRestore]);

  const handleVideoPlay = useCallback(() => {
    markVideoPlaying();
    handleTimeUpdate();
  }, [handleTimeUpdate, markVideoPlaying]);

  const handleVideoPause = useCallback(() => {
    markVideoPaused();
    handleTimeUpdate();
  }, [handleTimeUpdate, markVideoPaused]);

  // Seek video to a specific time and play
  const handleSeek = useCallback(
    (time: number) => {
      const video = videoRef.current;
      if (!video) return;
      wantPlayingRef.current = true;
      if (videoNeedsReload()) {
        reloadVideo({ currentTime: time, wasPlaying: true });
        return;
      }
      video.currentTime = time;
      video.play().catch(() => {});
    },
    [reloadVideo, videoNeedsReload, wantPlayingRef],
  );

  // Seek video without altering play/pause state
  const handleTimelineSeek = useCallback(
    (time: number) => {
      const video = videoRef.current;
      if (!video) return;
      if (videoNeedsReload()) {
        reloadVideo({ currentTime: time, wasPlaying: !video.paused });
        return;
      }
      video.currentTime = time;
    },
    [reloadVideo, videoNeedsReload],
  );

  const handleTogglePlay = useCallback(() => {
    const video = videoRef.current;
    if (!video) return;
    if (video.paused) {
      wantPlayingRef.current = true;
      if (videoNeedsReload()) {
        reloadVideo({ wasPlaying: true });
        return;
      }
      video.play().catch(() => {});
    } else {
      wantPlayingRef.current = false;
      video.pause();
    }
  }, [reloadVideo, videoNeedsReload, wantPlayingRef]);

  const handleRateChange = useCallback((rate: number) => {
    setPlaybackRate(rate);
    if (videoRef.current) {
      videoRef.current.playbackRate = rate;
    }
  }, []);

  // Keep the user at their current analysis position; desktop sticky or mobile floating player stays visible.
  const handleAnalysisSeek = useCallback(
    (time: number) => {
      handleTimelineSeek(time);
    },
    [handleTimelineSeek],
  );

  const handleHighlightSeek = useCallback(
    (startSeconds: number, version?: number) => {
      const targetSeconds = getHighlightSeekTime(
        startSeconds,
        videoRef.current?.duration,
        version,
      );
      handleSeek(targetSeconds);
    },
    [handleSeek],
  );

  if (analysisLoading) {
    return (
      <div className="flex items-center justify-center py-20">
        <div className="w-8 h-8 border-2 border-accent border-t-transparent rounded-full animate-spin" />
      </div>
    );
  }

  return (
    <div className="max-w-7xl mx-auto">
      <div className="flex items-center gap-3 mb-6">
        <Link
          to={historyLocation(searchProfileId ?? analysis?.profile_id, searchParams.get("archived") === "true")}
          aria-label="운동 기록으로 돌아가기"
          className="text-text-muted hover:text-text-primary transition-colors"
        >
          <svg
            className="w-5 h-5"
            fill="none"
            viewBox="0 0 24 24"
            stroke="currentColor"
            strokeWidth={2}
          >
            <path
              strokeLinecap="round"
              strokeLinejoin="round"
              d="M15.75 19.5 8.25 12l7.5-7.5"
            />
          </svg>
        </Link>
        <h1 className="text-xl font-bold text-text-primary">Session Detail</h1>
        {analysis && <div className="ml-auto flex flex-wrap items-center justify-end gap-2">
          {!isArchived && analysis.status === "COMPLETED" && (analysis.analysis_type ?? "wod") === "wod" && sessionId && profileId && <WorkoutShareDialog sessionId={sessionId} profileId={profileId} />}
          <HistoryArchiveAction result={analysis} />
        </div>}
      </div>

      {isArchived && <p role="status" className="mb-5 rounded-xl border border-border bg-bg-secondary p-4 text-sm text-text-secondary">보관한 기록입니다. 피로도·훈련 부하·운동 비교에서 제외되며, 분석과 수정은 복원 후 사용할 수 있습니다. 영상과 저장된 결과, 스트레칭은 보존됩니다.</p>}
      {!isArchived && analysis?.automatic_processing_cancelled_at && <p role="status" className="mb-5 rounded-xl border border-border bg-bg-secondary p-4 text-sm text-text-secondary">자동 분석이 중단된 기록입니다. 복원으로 분석이 자동 재개되지는 않습니다. 필요한 경우 새 재분석을 직접 실행할 수 있습니다.</p>}

      <SessionReviewWorkspace
        key={sessionId}
        activePanelId={activePanelId}
        onSelectPanel={setActivePanelId}
        player={({ isDocked, isMinimized }) => <>
          <div
            data-player-video-card="true"
            className="bg-bg-elevated border border-border rounded-xl overflow-hidden"
          >
            {videoUrl?.download_url ? (
              <>
                <div className="relative">
                  <video
                    ref={videoRef}
                    src={videoUrl.download_url}
                    controls
                    muted
                    playsInline
                    preload="metadata"
                    onLoadedMetadata={handleLoadedMetadata}
                    onTimeUpdate={handleTimeUpdate}
                    onSeeked={handleTimeUpdate}
                    onPlay={handleVideoPlay}
                    onPause={handleVideoPause}
                    onRateChange={handleTimeUpdate}
                    onError={handleVideoError}
                    className="w-full max-h-[36svh] bg-black object-contain sm:max-h-[50svh] lg:max-h-[calc(100dvh-20rem)]"
                  />
                  <TrackingBoxOverlay
                    videoRef={videoRef}
                    chunks={chunks}
                    loading={isMetadataLoading}
                  />
                </div>
                {videoPlaybackError && (
                  <div
                    role="alert"
                    className="flex flex-wrap items-center justify-between gap-2 border-t border-warning/30 bg-warning/10 px-3 py-2 text-xs text-warning"
                  >
                    <span>
                      동영상 재생 세션이 만료되었거나 연결이 끊어졌습니다.
                    </span>
                    <button
                      type="button"
                      onClick={() => {
                        wantPlayingRef.current = true;
                        reloadVideo({ wasPlaying: true });
                      }}
                      className="rounded border border-warning/40 bg-warning/15 px-2.5 py-1 font-medium text-warning hover:bg-warning/25"
                    >
                      동영상 다시 불러오기
                    </button>
                  </div>
                )}
              </>
            ) : (
              <div className="w-full aspect-video bg-bg-secondary flex items-center justify-center">
                <div className="text-center">
                  <svg
                    className="w-12 h-12 text-text-muted mx-auto mb-2"
                    fill="none"
                    viewBox="0 0 24 24"
                    stroke="currentColor"
                    strokeWidth={1}
                  >
                    <path
                      strokeLinecap="round"
                      strokeLinejoin="round"
                      d="m15.75 10.5 4.72-4.72a.75.75 0 0 1 1.28.53v11.38a.75.75 0 0 1-1.28.53l-4.72-4.72M4.5 18.75h9a2.25 2.25 0 0 0 2.25-2.25v-9a2.25 2.25 0 0 0-2.25-2.25h-9A2.25 2.25 0 0 0 2.25 7.5v9a2.25 2.25 0 0 0 2.25 2.25Z"
                    />
                  </svg>
                  <p className="text-text-muted text-sm">
                    {videoLoading
                      ? "Loading video..."
                      : videoError instanceof ApiError &&
                          videoError.status === 404
                        ? selectedKind
                          ? `${VIDEO_KIND_LABELS[selectedKind].label} video not available`
                          : "Video not available"
                        : videoError
                          ? "Unable to load video"
                          : "Video not available"}
                  </p>
                </div>
              </div>
            )}
          </div>

          <VideoTransportBar
            currentTime={currentTime}
            duration={duration}
            isPaused={isPaused}
            playbackRate={playbackRate}
            canControl={!!videoUrl?.download_url}
            chunks={timelineOrderedChunks}
            highlights={highlights}
            docked={isDocked ? (isMinimized ? "minimized" : "expanded") : undefined}
            onSeek={handleTimelineSeek}
            onTogglePlay={handleTogglePlay}
            onRateChange={handleRateChange}
          />

          {/* Video kind selector */}
          {!!sessionId && !!profileId && (
            <div className={isDocked ? "hidden" : "flex flex-wrap gap-2"}>
              {VIDEO_KINDS.map((kind) => {
                const cfg = VIDEO_KIND_LABELS[kind];
                const isSelected = kind === effectiveVideoKind;
                return (
                  <button
                    key={kind}
                    onClick={() => setSelectedKind(kind)}
                    aria-pressed={isSelected}
                    className={`
                      flex items-center gap-1.5 px-3 py-2 rounded-lg text-sm font-medium
                      transition-all duration-200 border
                      ${
                        isSelected
                          ? "bg-accent/15 border-accent/40 text-accent"
                          : "bg-bg-secondary border-transparent text-text-secondary hover:text-text-primary hover:bg-bg-tertiary"
                      }
                    `}
                    title={cfg.desc}
                  >
                    <span>{cfg.icon}</span>
                    {cfg.label}
                  </button>
                );
              })}
            </div>
          )}
        </>}
        panels={isArchived && analysis ? [{ id: "archived", label: "보관 기록", content: <ArchivedSessionContent analysis={analysis} chunks={chunks} seek={handleAnalysisSeek} seekHighlight={handleHighlightSeek} canSeek={!!videoUrl?.download_url} /> }] : [
          { id: "summary", label: "영상 요약", content: <>
          {/* WOD Description summary card */}
          <div
            data-testid="session-summary-wod-description"
            className="bg-bg-elevated border border-border rounded-xl p-4"
          >
            <div className="flex flex-wrap items-center justify-between gap-2">
              <h2 className="text-sm font-semibold text-text-primary">
                WOD Description
              </h2>
              <button
                type="button"
                onClick={openWodDescriptionEditor}
                className="text-xs font-semibold text-accent hover:underline focus:outline-none flex items-center gap-1"
              >
                <span>✏️</span>{" "}
                {wodDescription
                  ? "수정 및 전체 재분석"
                  : "WOD 설명 등록 및 재분석"}
              </button>
            </div>
            {wodDescription ? (
              <p className="text-text-primary text-sm mt-2 whitespace-pre-wrap bg-bg-secondary p-3 rounded-lg border border-border">
                {wodDescription}
              </p>
            ) : (
              <p className="text-text-muted text-xs mt-1.5 italic">
                등록된 WOD 설명이 없습니다. 위 버튼을 눌러 WOD 설명을 입력하고 재분석할 수 있습니다.
              </p>
            )}
            {sessionAnalysis?.movement_hints &&
              sessionAnalysis.movement_hints.length > 0 && (
                <div className="mt-3 flex flex-wrap items-center gap-1.5">
                  <span className="text-xs text-text-muted mr-1">계획 종목:</span>
                  {sessionAnalysis.movement_hints.map((movement) => (
                    <span
                      key={movement}
                      className="rounded-md bg-accent/10 px-2 py-0.5 text-xs text-accent font-medium"
                    >
                      {movement}
                    </span>
                  ))}
                </div>
              )}
          </div>

          {/* AI Analysis */}
          <div className="bg-bg-elevated border border-border rounded-xl p-5">
            <div className="mb-4 flex flex-wrap items-start justify-between gap-3">
              <h2 className="text-lg font-semibold text-text-primary">
                AI Analysis
              </h2>
              <div className="flex gap-2">
                <button
                  type="button"
                  onClick={() => void markSessionAccurate()}
                  disabled={feedbackMutation.isPending}
                  className="rounded-lg border border-success/30 px-3 py-1.5 text-xs font-medium text-success hover:bg-success/10 focus:outline-none focus:ring-2 focus:ring-success disabled:opacity-50"
                >
                  Accurate
                </button>
                <button
                  type="button"
                  onClick={openSessionMistake}
                  disabled={feedbackMutation.isPending}
                  className="rounded-lg border border-border px-3 py-1.5 text-xs font-medium text-text-secondary hover:bg-bg-tertiary focus:outline-none focus:ring-2 focus:ring-accent disabled:opacity-50"
                >
                  Report a mistake
                </button>
              </div>
            </div>
            {hasChunkCorrections && (
              <div className="mb-4 rounded-lg border border-warning/30 bg-warning/5 px-3 py-2 text-sm text-warning">
                Generated before your corrections. The original session summary
                has not been regenerated.
              </div>
            )}
            {sessionFeedback && (
              <div className="mb-4 flex items-center justify-between gap-3 rounded-lg border border-success/20 bg-success/5 px-3 py-2 text-xs text-success">
                <p>
                  {sessionFeedback.correction?.accurate
                    ? "You marked this session analysis as accurate."
                    : "Your session feedback was saved."}
                </p>
                <button
                  type="button"
                  onClick={() => void undoFeedback(sessionFeedback)}
                  disabled={undoFeedbackMutation.isPending}
                  className="shrink-0 font-medium text-text-secondary hover:text-text-primary hover:underline focus:outline-none focus:ring-2 focus:ring-accent disabled:opacity-50"
                >
                  Clear
                </button>
              </div>
            )}
            {feedbackMutation.isError && !dialog && (
              <p
                role="alert"
                className="mb-4 rounded-lg border border-error/30 bg-error/10 px-3 py-2 text-sm text-error"
              >
                {feedbackError(feedbackMutation.error)}
              </p>
            )}
            {analysis?.status?.toLowerCase() === "completed" ? (
              <AnalysisOverview
                analysis={analysis}
                seek={handleAnalysisSeek}
                seekHighlight={handleHighlightSeek}
                canSeek={!!videoUrl?.download_url}
              />
            ) : analysis?.status?.toLowerCase() === "processing" ||
              analysis?.status?.toLowerCase() === "pending" ? (
              <div className="flex items-center gap-3 text-text-secondary">
                <div className="w-5 h-5 border-2 border-accent border-t-transparent rounded-full animate-spin" />
                <span className="text-sm">
                  Analysis in progress...
                  {analysisWallClockMs != null && analysisWallClockMs > 0
                    ? ` (경과 시간: ${formatDurationMs(analysisWallClockMs)})`
                    : ""}
                </span>
              </div>
            ) : analysis?.status?.toUpperCase() === "CANCELLED" ? (
              <div className="whitespace-pre-wrap text-sm text-text-secondary"><p role="status">중단됨</p>{analysis.output}</div>
            ) : analysis?.output ? (
              <div className="bg-bg-secondary p-4 rounded-xl border border-border">
                {analysis.status?.toLowerCase() === "failed" && (
                  <p role="status" className="mb-2 text-sm font-medium text-error">
                    Analysis failed.
                  </p>
                )}
                <div className="max-h-96 overflow-auto text-text-primary text-sm leading-relaxed whitespace-pre-wrap font-sans">
                  {analysis.output}
                </div>
              </div>
            ) : (
              <p className="text-text-muted text-sm">No analysis data.</p>
            )}
          </div>
          </> },
          { id: "performance", label: "수행 이력·벤치마크", content: <>
          {analysis?.status === "COMPLETED" && profileId && sessionId && <WorkoutProgressPanel key={`progress:${profileId}:${sessionId}`} sessionId={sessionId} profileId={profileId} sourceUpdatedAt={analysis.updated_at} wodDescription={wodDescription} isOriginal={effectiveVideoKind === "merged"} currentTime={currentTime} duration={duration} seek={handleAnalysisSeek} />}
          </> },
          { id: "timeline", label: "시계열", content: <>
          {analysis && (
            <SensorTimelinePanel
              key={`${sessionId}:${profileId}:${effectiveVideoKind}`}
              timelineResponse={sensorTimelineResponse}
              isLoading={sensorTimelineLoading}
              currentTime={currentTime}
              onSeekMedia={handleTimelineSeek}
              isMergedVideo={effectiveVideoKind === "merged"}
              onReprocess={
                sessionId && profileId && !isArchived && !analysis.automatic_processing_cancelled_at
                  ? () => reprocessSensorMutation.mutate({ sessionId, profileId })
                  : undefined
              }
              isReprocessing={reprocessingThisSession && reprocessSensorMutation.isPending}
              reprocessError={reprocessingThisSession ? reprocessSensorMutation.error?.message : undefined}
              onRefreshStatus={sensorTimelineFailed || sensorTimelineResponse?.status === "pending" ? () => {
                sensorPollingBudget.current.startedAtMs = Date.now();
                void refetchSensorTimeline();
              } : undefined}
              sessionId={sessionId}
              profileId={profileId}
              h10MemoryData={h10MemoryData}
            />
          )}
          {analysis && <HeartRateSummaryPanel summary={analysis.heart_rate} />}
          {sessionId && profileId && (
            <ActivitySummaryPanel
              sessionId={sessionId}
              profileId={profileId}
              sourceUpdatedAt={analysis?.status.toUpperCase() === "COMPLETED" ? analysis.updated_at : undefined}
            />
          )}
      {/* Chunk metrics and H10 internal recording stay next to the main player. */}
      {chunks.length > 0 && (
        <div className="mt-6">
          <ChunkMetricsChart
            chunks={chunks}
            currentTime={currentTime}
            onSeek={handleSeek}
          />
        </div>
      )}
      {sessionId && profileId && <H10MemoryPanel key={`h10:${profileId}:${sessionId}`} sessionId={sessionId} profileId={profileId} />}

          </> },
          { id: "guidance", label: "구간 피드백", content: <>
            <GuidanceTimeline
              chunks={chunks}
              currentTime={currentTime}
              selectedChunkId={selectedChunk?.id}
              feedbackByChunk={feedbackByChunk}
              selectedReanalysisChunkIds={selectedReanalysisChunkIds}
              bulkRunStatusByChunk={bulkRunStatusByChunk}
              reanalysisBusy={
                bulkReanalysisMutation.isPending || reanalysisMutation.isPending
              }
              reanalysisSelectionLimitReached={
                selectedReanalysisChunkIds.size >= BULK_REANALYSIS_LIMIT
              }
              onSeek={handleSeek}
              onInspect={showInspector}
              onCorrect={openCorrection}
              onReanalyze={requestReanalysis}
              onToggleReanalysisSelection={toggleReanalysisSelection}
            />

            <section
              className="rounded-xl border border-border bg-bg-elevated p-4"
              aria-labelledby="bulk-reanalysis-heading"
            >
              <div className="flex items-start justify-between gap-3">
                <div>
                  <h2
                    id="bulk-reanalysis-heading"
                    className="text-sm font-semibold text-text-primary"
                  >
                    Bulk re-analysis
                  </h2>
                  <p className="mt-1 text-xs leading-relaxed text-text-muted">
                    Select up to {BULK_REANALYSIS_LIMIT} chunks below. Each
                    selected chunk uses one AI call; the server&apos;s rolling
                    quota and active-run checks still apply.
                  </p>
                </div>
                <span className="shrink-0 rounded-md bg-bg-tertiary px-2 py-1 text-xs font-medium text-text-secondary">
                  {selectedChunksForReanalysis.length}/{BULK_REANALYSIS_LIMIT}
                </span>
              </div>

              <div className="mt-3 flex flex-wrap gap-2">
                <button
                  type="button"
                  onClick={selectAllChunksForReanalysis}
                  disabled={
                    chunks.length === 0 ||
                    bulkReanalysisMutation.isPending ||
                    reanalysisMutation.isPending
                  }
                  className="rounded-md border border-border px-2.5 py-1.5 text-xs font-medium text-text-secondary hover:bg-bg-tertiary hover:text-text-primary focus:outline-none focus:ring-2 focus:ring-accent disabled:cursor-not-allowed disabled:opacity-40"
                >
                  {chunks.length > BULK_REANALYSIS_LIMIT
                    ? `Select first ${BULK_REANALYSIS_LIMIT}`
                    : "Select all"}
                </button>
                <button
                  type="button"
                  onClick={clearReanalysisSelection}
                  disabled={
                    selectedChunksForReanalysis.length === 0 ||
                    bulkReanalysisMutation.isPending
                  }
                  className="rounded-md border border-border px-2.5 py-1.5 text-xs font-medium text-text-secondary hover:bg-bg-tertiary hover:text-text-primary focus:outline-none focus:ring-2 focus:ring-accent disabled:cursor-not-allowed disabled:opacity-40"
                >
                  Clear
                </button>
                <button
                  type="button"
                  onClick={requestBulkReanalysis}
                  disabled={
                    selectedChunksForReanalysis.length === 0 ||
                    bulkReanalysisMutation.isPending ||
                    reanalysisMutation.isPending
                  }
                  className="rounded-md border border-accent/40 px-2.5 py-1.5 text-xs font-semibold text-accent hover:bg-accent/10 focus:outline-none focus:ring-2 focus:ring-accent disabled:cursor-not-allowed disabled:opacity-40"
                >
                  {bulkReanalysisMutation.isPending
                    ? "Queueing…"
                    : `Re-analyze selected (${selectedChunksForReanalysis.length})`}
                </button>
              </div>

              <div className="mt-3 text-xs" role="status" aria-live="polite">
                {bulkReanalysisMutation.isPending && (
                  <p className="text-warning">
                    Queueing {selectedChunksForReanalysis.length} selected
                    chunks one at a time…
                  </p>
                )}
                {!bulkReanalysisMutation.isPending && bulkReanalysisResult && (
                  <p
                    className={
                      bulkReanalysisResult.failures.length > 0
                        ? "text-warning"
                        : "text-success"
                    }
                  >
                    Queued {bulkReanalysisResult.queuedRuns.length} of{" "}
                    {bulkReanalysisResult.requestedChunkIds.length} chunks.
                    {bulkReanalysisResult.failures.length > 0
                      ? " Chunks that failed remain selected for review or retry."
                      : ` ${terminalBulkRunCount} of ${bulkReanalysisResult.queuedRuns.length} attempts finished.`}
                  </p>
                )}
              </div>

              {bulkReanalysisResult &&
                bulkReanalysisResult.failures.length > 0 && (
                  <details className="mt-2 rounded-md border border-warning/20 bg-warning/5 px-2.5 py-2 text-xs text-warning">
                    <summary className="cursor-pointer font-medium">
                      {bulkReanalysisResult.failures.length} not queued
                    </summary>
                    <ul className="mt-2 space-y-1 pl-4">
                      {bulkReanalysisResult.failures.map((failure) => (
                        <li key={failure.chunkId} className="list-disc">
                          Chunk {failure.chunkId}: {failure.message}
                        </li>
                      ))}
                    </ul>
                  </details>
                )}
            </section>

            {chunkPollingStopped && <p role="status" className="text-sm text-warning">
              Automatic status updates are paused. The analysis continues on the server.{" "}
              <button type="button" className="underline" onClick={resumeChunkPolling}>Resume status updates</button>
            </p>}

            {selectedChunk && (
              <div ref={inspectorRef}>
                <ChunkInspector
                  key={selectedChunk.id}
                  sessionId={sessionId!}
                  chunk={selectedChunk}
                  feedback={feedbackByChunk.get(selectedChunk.id)}
                  runs={runs}
                  runsLoading={runsLoading}
                  creatingRun={
                    reanalysisMutation.isPending ||
                    (bulkReanalysisMutation.isPending &&
                      selectedReanalysisChunkIds.has(selectedChunk.id))
                  }
                  reanalysisError={
                    reanalysisMutation.isError
                      ? feedbackError(reanalysisMutation.error)
                      : undefined
                  }
                  onCreateRun={() => requestReanalysis(selectedChunk)}
                  onCorrect={() => openCorrection(selectedChunk)}
                  onUndoCorrection={
                    feedbackByChunk.has(selectedChunk.id)
                      ? () =>
                          void undoFeedback(feedbackByChunk.get(selectedChunk.id)!)
                      : undefined
                  }
                  onUseCandidate={(correction, runId) =>
                    openCandidateCorrection(selectedChunk, correction, runId)
                  }
                  onSeekMain={handleTimelineSeek}
                />
              </div>
            )}

            {stretchRecommendations.length > 0 && (
              <section className="rounded-xl border border-border bg-bg-elevated p-4">
                <div className="flex items-center justify-between mb-3">
                  <div className="flex items-center gap-2">
                    <span>🧘</span>
                    <h2 className="text-lg font-semibold text-text-primary">
                      Stretch Recommendations
                    </h2>
                  </div>
                  <Link
                    to="/stretches"
                    className="text-xs text-accent hover:text-accent-hover font-semibold transition-colors flex items-center gap-1"
                  >
                    <span>View All</span>
                    <span>→</span>
                  </Link>
                </div>
                <div className="space-y-3">
                  {stretchRecommendations.map((rec, idx) => {
                    const resolved = stretchLookup.get(
                      normalizeStretchKey(rec.stretch),
                    );
                    return (
                      <div
                        key={`${rec.stretch}-${idx}`}
                        className="rounded-xl border border-border bg-bg-secondary p-3.5 transition-colors hover:border-accent/40"
                      >
                        {resolved &&
                        (resolved.image_url || resolved.video_url) ? (
                          <div className="mb-3 grid gap-2">
                            {resolved.image_url && (
                              <div className="overflow-hidden rounded-lg border border-border bg-black max-h-40 flex items-center justify-center">
                                <img
                                  src={resolved.image_url}
                                  alt={rec.stretch}
                                  className="w-full h-40 object-cover rounded-lg"
                                />
                              </div>
                            )}
                            {resolved.video_url && (
                              <div className="overflow-hidden rounded-lg border border-border bg-black max-h-40 flex items-center justify-center">
                                <video
                                  src={resolved.video_url}
                                  controls
                                  muted
                                  playsInline
                                  preload="metadata"
                                  className="w-full h-40 object-contain rounded-lg"
                                />
                              </div>
                            )}
                          </div>
                        ) : null}
                        <div className="flex items-center justify-between mb-1.5">
                          <div className="flex items-center gap-2">
                            <span className="font-bold text-text-primary text-sm">
                              {rec.stretch}
                            </span>
                            <span className="rounded-md bg-accent/10 text-accent border border-accent/20 px-2 py-0.5 text-[10px] font-semibold">
                              {rec.target_area}
                            </span>
                          </div>
                          {rec.provisional && (
                            <span className="rounded bg-amber-500/20 text-amber-400 px-2 py-0.5 text-[10px] font-semibold">
                              Provisional
                            </span>
                          )}
                        </div>
                        <p className="text-xs text-text-secondary leading-relaxed">
                          {rec.reason}
                        </p>
                        {resolved?.description &&
                          resolved.description !== rec.reason && (
                            <p className="text-[11px] text-text-muted mt-1.5 leading-relaxed border-t border-border-subtle pt-1.5">
                              {resolved.description}
                            </p>
                          )}
                        {(rec.duration_hint || resolved?.duration_hint) && (
                          <p className="text-[11px] text-text-muted mt-2 flex items-center gap-1 font-medium">
                            <span>⏱️</span>{" "}
                            {rec.duration_hint || resolved?.duration_hint}
                          </p>
                        )}
                        {(rec.caution || resolved?.caution) && (
                          <div className="text-[11px] text-amber-400 mt-2 p-2 rounded bg-amber-500/10 border border-amber-500/20 flex items-start gap-1.5">
                            <span className="shrink-0">⚠️</span>
                            <span>{rec.caution || resolved?.caution}</span>
                          </div>
                        )}
                      </div>
                    );
                  })}
                </div>
              </section>
            )}

            {relatedWodsData?.related && relatedWodsData.related.length > 0 && (
              <section className="rounded-xl border border-border bg-bg-elevated p-4">
                <h2 className="text-lg font-semibold text-text-primary mb-3">
                  Related Past WODs
                </h2>
                <div className="space-y-2">
                  {relatedWodsData.related.map((item) => (
                    <Link
                      key={item.session_id}
                      to={`/sessions/${item.session_id}?profile_id=${profileId}`}
                      className="block rounded-lg border border-border bg-bg-secondary p-3 transition-colors hover:border-accent/40 hover:bg-bg-tertiary"
                    >
                      <div className="flex items-center justify-between text-xs text-text-muted mb-1">
                        <span>
                          {new Date(item.created_at).toLocaleDateString()}
                        </span>
                        <span className="font-semibold text-accent">
                          {item.movement.movement}
                          {item.movement.weight_raw
                            ? ` · ${item.movement.weight_raw}`
                            : ""}
                        </span>
                      </div>
                      {item.wod_description && (
                        <p className="text-xs text-text-secondary line-clamp-2 leading-relaxed">
                          {item.wod_description}
                        </p>
                      )}
                    </Link>
                  ))}
                </div>
              </section>
            )}
          </> },
          { id: "details", label: "세션 정보·재분석", content: <>
          {analysis && profileId && sessionId && <WODTrainingPanel key={`${profileId}:${sessionId}`} sessionId={sessionId} profileId={profileId} scoreJSON={analysis.session_score} heartRate={analysis.heart_rate} currentTime={currentTime} isOriginal={effectiveVideoKind === "merged"} seek={handleTimelineSeek} />}
          {/* Session metadata */}
          {analysis && (
            <div className="bg-bg-elevated border border-border rounded-xl p-4">
              <div className="grid grid-cols-2 gap-4 text-sm">
                <div>
                  <p className="text-text-muted">Session ID</p>
                  <p className="text-text-primary font-mono text-xs mt-0.5 break-all">
                    {analysis.session_id}
                  </p>
                </div>
                <div>
                  <p className="text-text-muted">Status</p>
                  <p className="text-text-primary mt-0.5 capitalize">
                    {historyStatusLabel(analysis.status)}
                  </p>
                </div>
                <div>
                  <p className="text-text-muted">Workout Time</p>
                  <p className="text-text-primary mt-0.5">
                    {formatDate(analysis.workout_at || analysis.created_at)}
                  </p>
                </div>
                <div>
                  <p className="text-text-muted">Workout Type</p>
                  <p className="text-text-primary mt-0.5 capitalize">
                    {analysis.workout_type || "—"}
                  </p>
                </div>
                {analysisWallClockMs != null && analysisWallClockMs > 0 && (
                  <div data-testid="metadata-analysis-duration">
                    <p className="text-text-muted">
                      {isAnalysisInProgress ? "분석 경과 시간" : "총 분석 소요 시간"}
                    </p>
                    <p className="text-text-primary mt-0.5 font-medium">
                      {formatDurationMs(analysisWallClockMs)}
                    </p>
                  </div>
                )}
                {analysis.sensor_state && analysis.sensor_state !== "NONE" && (
                  <div>
                    <p className="text-text-muted">Polar Sensor</p>
                    <p className="text-text-primary mt-0.5 capitalize">
                      {analysis.sensor_state === "COMPLETED" ? "측정 처리 완료" : analysis.sensor_state}
                    </p>
                  </div>
                )}
                {sessionAnalysis?.coverage_status && (
                  <div>
                    <p className="text-text-muted">Media coverage</p>
                    <p className="text-text-primary mt-0.5 capitalize">
                      {sessionAnalysis.coverage_status.replaceAll("_", " ")}
                    </p>
                  </div>
                )}
                <div className="col-span-2 border-t border-border pt-3 mt-1">
                  <div className="flex items-center justify-between">
                    <p className="text-text-muted">WOD Description</p>
                    <button
                      type="button"
                      onClick={openWodDescriptionEditor}
                      className="text-xs font-semibold text-accent hover:underline focus:outline-none flex items-center gap-1"
                    >
                      <span>✏️</span> {wodDescription ? "수정 및 전체 재분석" : "WOD 설명 등록 및 재분석"}
                    </button>
                  </div>
                  {wodDescription ? (
                    <p className="text-text-primary text-sm mt-1 whitespace-pre-wrap bg-bg-secondary p-3 rounded-lg border border-border">
                      {wodDescription}
                    </p>
                  ) : (
                    <p className="text-text-muted text-xs mt-1 italic">
                      등록된 WOD 설명이 없습니다. 위 버튼을 눌러 WOD 설명을 입력하고 재분석할 수 있습니다.
                    </p>
                  )}
                </div>
                {sessionAnalysis?.movement_hints &&
                  sessionAnalysis.movement_hints.length > 0 && (
                    <div className="col-span-2 border-t border-border pt-3 mt-1">
                      <p className="text-text-muted">
                        Planned movements (계획된 종목)
                      </p>
                      <div className="mt-2 flex flex-wrap gap-1.5">
                        {sessionAnalysis.movement_hints.map((movement) => (
                          <span
                            key={movement}
                            className="rounded-md bg-accent/10 px-2 py-1 text-xs text-accent font-medium"
                          >
                            {movement}
                          </span>
                        ))}
                      </div>
                    </div>
                  )}
                {sessionAnalysis?.additional_observed_movements &&
                  sessionAnalysis.additional_observed_movements.length > 0 && (
                    <div className="col-span-2 border-t border-border pt-3 mt-1">
                      <p className="text-text-muted">
                        Additional observed movements (영상 추가 관찰 동작)
                      </p>
                      <div className="mt-2 flex flex-wrap gap-1.5">
                        {sessionAnalysis.additional_observed_movements.map(
                          (movement) => (
                            <span
                              key={movement}
                              className="rounded-md bg-info/10 px-2 py-1 text-xs text-info"
                            >
                              {movement}
                            </span>
                          ),
                        )}
                      </div>
                      <p className="mt-2 text-xs text-text-muted">
                        Video observations are shown separately and do not
                        change the entered WOD.
                      </p>
                    </div>
                  )}
              </div>
            </div>
          )}

          <SessionReanalysisPanel
            sessionId={sessionId!}
            originalAnalysis={
              analysis
                ? {
                    ...analysis,
                    wod_description: wodDescription || analysis.wod_description,
                  }
                : undefined
            }
            chunkBatchReady={chunkBatchReadyForSessionReanalysis}
            chunkBatchBlockedReason={chunkBatchBlockedReason}
            unconfirmedCandidateCount={unconfirmedBulkCandidateCount}
            currentTime={currentTime}
            isOriginal={effectiveVideoKind === "merged"}
          />

          {analysis?.session_fatigue && (
            <WorkoutFatiguePanel fatigue={analysis.session_fatigue} />
          )}

          <SessionCostCard
            sessionId={sessionId!}
            fallbackDurationMs={analysisWallClockMs}
            isProcessing={isAnalysisInProgress}
          />

          </> },
          { id: "device", label: "온디바이스 AI", content: <>
            {sessionId && profileId && (
              <OnDeviceAiPanel
                key={`${profileId}:${sessionId}`}
                sessionId={sessionId}
                profileId={profileId}
                onSeekMedia={handleTimelineSeek}
                captureSegments={sensorTimelineResponse?.video_mapping?.segments}
              />
            )}
          </> },
        ]}
      />

      {dialog && !isArchived && (
        <FeedbackDialog
          targetType={dialog.targetType}
          chunkLabel={
            dialog.chunk
              ? `chunk ${dialog.chunk.id} (${dialog.chunk.media_start_secs ?? "unknown"}s–${dialog.chunk.media_end_secs ?? "unknown"}s)`
              : undefined
          }
          movementSuggestions={movementSuggestions}
          existing={dialog.existing}
          preset={dialog.preset}
          pending={feedbackMutation.isPending || undoFeedbackMutation.isPending}
          error={
            feedbackMutation.isError
              ? feedbackError(feedbackMutation.error)
              : undoFeedbackMutation.isError
                ? feedbackError(undoFeedbackMutation.error)
                : undefined
          }
          onClose={closeFeedbackDialog}
          onSubmit={submitFeedback}
          onUndo={
            dialog.existing ? () => undoFeedback(dialog.existing!) : undefined
          }
        />
      )}
    </div>
  );
}
