import type { ActivitySummary } from "../../../shared/activity";

const reasonLabels: Record<string, string> = {
  enqueue_failed: "Activity review dispatch failed before starting.",
  execution_failed: "Activity review stopped with an execution error.",
  poll_enqueue_failed: "Failed to schedule batch completion check.",
  queue_timeout: "Queued review did not start within the expected window.",
  poll_stalled: "Scheduled batch progress check missed its window.",
  execution_stalled: "Review worker stopped reporting progress.",
  incomplete_windows: "Some intervals remain unfinished and can be continued.",
};

export function shouldShowActivityReviewResume(summary?: ActivitySummary | null): boolean {
  return !!summary?.available && summary.can_resume === true;
}

export function activityReviewResumeReasonLabel(reason?: string): string {
  if (!reason) {
    return "Activity review paused before finishing remaining intervals.";
  }
  return reasonLabels[reason] ?? "Activity review paused before finishing remaining intervals.";
}
