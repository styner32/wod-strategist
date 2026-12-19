import {
  confirmedPerformanceInput,
  extractWodLoads,
  findCoveringConfirmedRecord,
  incompleteRepCount,
  observedReps,
  performanceDraft,
  rememberedMovementDefaults,
  timelineProgressIntervals,
  type ConfirmPerformanceRecord,
  type MovementDraftDefaults,
  type PerformanceRecord,
  type WorkoutProgress,
} from "../../../shared/workoutProgress";

const MAX_BATCH_CONFIRM_RECORDS = 100;

export function buildBatchConfirmableRecords(
  progress: WorkoutProgress | null | undefined,
  activeRecords: PerformanceRecord[],
  wodDescription?: string,
  movementDefaults?: Record<string, MovementDraftDefaults>,
): ConfirmPerformanceRecord[] {
  if (!progress) return [];

  const occupiedSpans = activeRecords
    .filter((record) => record.status === "confirmed")
    .map((record) => ({
      start_secs: record.start_secs,
      end_secs: record.end_secs,
    }));

  const sortedIntervals = timelineProgressIntervals(progress, activeRecords)
    .slice()
    .sort((a, b) => a.start_secs - b.start_secs);

  const candidates: ConfirmPerformanceRecord[] = [];

  for (const interval of sortedIntervals) {
    if (candidates.length >= MAX_BATCH_CONFIRM_RECORDS) break;
    if (interval.activity !== "exercise") continue;
    const movement = interval.movement?.trim();
    if (!movement) continue;
    if (findCoveringConfirmedRecord(interval, activeRecords) != null) continue;
    if (incompleteRepCount(interval) > 0 && observedReps(interval) == null) {
      continue;
    }

    const overlapsOccupied = occupiedSpans.some(
      (span) =>
        span.start_secs < interval.end_secs - 1e-6 &&
        span.end_secs > interval.start_secs + 1e-6,
    );
    if (overlapsOccupied) continue;

    const wodLoads = extractWodLoads(wodDescription, movement);
    const fallbackLoad =
      interval.load == null && wodLoads.length === 1 ? wodLoads[0] : null;
    const defaults = rememberedMovementDefaults(
      movement,
      activeRecords,
      movementDefaults,
    );
    const draft = performanceDraft(interval, undefined, fallbackLoad, defaults);
    const input = confirmedPerformanceInput(
      interval,
      { ...draft, reviewed: true },
      progress,
    );
    if (!input) continue;

    candidates.push(input);
    occupiedSpans.push({
      start_secs: input.start_secs,
      end_secs: input.end_secs,
    });
  }

  return candidates;
}
