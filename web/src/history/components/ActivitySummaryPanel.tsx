import { memo } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { historyPollInterval, historyPollingStopped, resetHistoryPolling } from "../historyPolling";
import { activityReviewResumeReasonLabel, shouldShowActivityReviewResume } from "../activityReviewResume";
import { api } from "../../api/client";
import { activityReviewPending, activityReviewResumePath, activitySummaryPath, type ActivitySummary } from "../../../../shared/activity";

const labels: Record<ActivitySummary["review_state"], string> = {
  disabled: "Review disabled — provisional observations", unavailable: "Not evaluated", provisional: "Provisional observations", queued: "Review queued", running: "Review in progress",
  completed: "Review complete", partial: "Review with unresolved intervals", failed: "Review failed — provisional observations",
};

const clockLabels = { capture: "Recording elapsed time", media: "Video time", chunk: "Time within source clip" };
const gapReasons: Record<string, string> = {
  capture_gap: "Recording gap",
  review_failed: "Review unavailable for this interval",
  analysis_incomplete: "Analysis is incomplete",
  incomplete_cycle: "Only part of a repetition is visible",
  occlusion: "View obstructed",
  target_not_visible: "Target athlete out of camera view",
  target_not_visible_sensor_active: "Target athlete out of camera view (sensor movement detected)",
  unsupported_movement_or_unit: "Movement could not be counted",
  unassessable_target_or_activity: "The athlete or movement is unclear",
};

export const ActivitySummaryPanel = memo(function ActivitySummaryPanel({
  sessionId,
  profileId,
  sourceUpdatedAt,
}: {
  sessionId: string;
  profileId: number;
  sourceUpdatedAt?: string;
}) {
  const client = useQueryClient();
  const key = ["activity-summary", profileId, sessionId];
  // A review may finish before the full analysis publishes its totals.
  if (sourceUpdatedAt) key.push(sourceUpdatedAt);
  const query = useQuery({
    queryKey: key,
    queryFn: () => api.get<ActivitySummary>(activitySummaryPath(sessionId, profileId)),
    enabled: !!sessionId && profileId > 0,
    refetchInterval: (query) => {
      const summary = query.state.data;
      const isActivelyProcessing =
        summary?.review_state === "queued" || summary?.review_state === "running";
      const work = activityReviewPending(summary)
        ? JSON.stringify([summary?.source_version, summary?.media_generation, isActivelyProcessing])
        : undefined;
      return historyPollInterval(query, work, true, isActivelyProcessing ? 40 : 4);
    },
  });
  const resumeMutation = useMutation({
    mutationFn: () => api.post<ActivitySummary>(activityReviewResumePath(sessionId, profileId)),
    // Resume returns the chunk ledger. Only GET supplies final WOD totals.
    onSettled: () => {
      resetHistoryPolling(client, key);
      return client.invalidateQueries({ queryKey: key });
    },
  });
  const data = query.data;
  const pollingStopped = historyPollingStopped(client, key, query.dataUpdatedAt);
  const showResumeAction = shouldShowActivityReviewResume(data);
  if (!data?.available) return null;
  return <section className="rounded-xl border border-slate-700 bg-slate-900 p-4 text-slate-100">
    <h2 className="font-semibold">Observed workout activity</h2>
    {data.totals_source === "workout_progress" ? (
      <p className="text-sm text-sky-300">Totals from full WOD analysis · Chunk review {data.review_state}</p>
    ) : (
      <p className="text-sm text-sky-300">{labels[data.review_state]}</p>
    )}
    {showResumeAction && <div className="mt-2 flex flex-wrap items-center justify-between gap-2 rounded-lg border border-amber-500/40 bg-amber-950/30 px-3 py-2">
      <p className="text-sm text-amber-200">{activityReviewResumeReasonLabel(data.resume_reason)}</p>
      <button
        type="button"
        disabled={resumeMutation.isPending}
        aria-busy={resumeMutation.isPending}
        className="rounded-md bg-amber-500 px-3 py-1.5 text-xs font-semibold text-slate-950 hover:bg-amber-400 disabled:cursor-not-allowed disabled:opacity-60"
        onClick={() => resumeMutation.mutate()}
      >
        {resumeMutation.isPending ? "Resuming..." : "Resume activity review"}
      </button>
    </div>}
    {resumeMutation.isError && <p role="alert" className="mt-1 text-xs text-rose-300">
      {resumeMutation.error instanceof Error ? resumeMutation.error.message : "Failed to resume activity review."}
    </p>}
    {pollingStopped && <p role="status" className="mt-2 text-sm text-amber-300">
      Automatic status updates are paused.{' '}
      <button type="button" className="underline" onClick={() => {
        resetHistoryPolling(client, key);
        void query.refetch();
      }}>Resume status updates</button>
    </p>}
    <ul className="mt-2 space-y-1">{data.movements.map(item => <li key={`${item.movement}/${item.unit}`}>
      {item.movement}: {item.unit === "reps" ? `${item.count} observed repetitions` : `${item.seconds.toFixed(2)} observed seconds`}
    </li>)}</ul>
    {!data.movements.length && <p>No countable observations yet.</p>}
    {data.unassessed.length > 0 && <details className="mt-2 text-amber-300"><summary>{data.unassessed.length} unassessed intervals</summary>
      <ul>{data.unassessed.map((gap, index) => <li key={index}>{clockLabels[gap.clock]}: {gap.start_secs == null || gap.end_secs == null ? "Time unknown" : `${gap.start_secs.toFixed(2)}–${gap.end_secs.toFixed(2)}s`} · {gapReasons[gap.reason] ?? "This interval could not be assessed"}{gap.movement ? ` (${gap.movement})` : ""}</li>)}</ul>
    </details>}
    <p className="mt-2 text-xs text-slate-400">Recorded observations only. Review does not guarantee an exact total or judge competition-valid repetitions.</p>
  </section>;
});
