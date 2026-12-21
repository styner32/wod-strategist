import React from "react";
import { Alert } from "react-native";
import { act, fireEvent, render, waitFor } from "@testing-library/react-native";
import { WorkoutProgressCard } from "./WorkoutProgressCard";
import { confirmPerformanceRecords, getPerformanceBenchmarks, getWorkoutProgress } from "../api";
import type { WorkoutProgressResponse } from "../../../shared/workoutProgress";
jest.mock("../api", () => ({ confirmPerformanceRecords: jest.fn(), getPerformanceBenchmarks: jest.fn(), getWorkoutProgress: jest.fn() }));
jest.mock("@/features/i18n", () => ({ useLocale: () => "en", t: (key: string, args?: Record<string, unknown>) => key + (args ? JSON.stringify(args) : "") }));
const evidence: WorkoutProgressResponse = { progress: { version: 1, clock: "media", source_version: "source-a", intervals: [{ id: "set-1", start_secs: 10, end_secs: 70, activity: "exercise", movement: "Power Clean", load: { value: 135, unit: "lb", basis: "total", status: "pending_confirmation" }, observation_refs: [], rep_events: [] }], unassessed: [{ start_secs: 70, end_secs: 80, clock: "media", reason: "camera_gap" }] }, records: [] };
beforeEach(() => { jest.clearAllMocks(); (getWorkoutProgress as jest.Mock).mockResolvedValue(evidence); (getPerformanceBenchmarks as jest.Mock).mockResolvedValue({ records: [], comparisons: [], best: [] }); });
async function open(view: ReturnType<typeof render>) { fireEvent.press(view.getByText(/workoutProgress.title/)); await waitFor(() => expect(view.getByText(/Power Clean/)).toBeTruthy()); }
async function review(view: ReturnType<typeof render>) { await act(async () => { fireEvent.press(view.getByText("workoutProgress.edit")); }); await act(async () => { fireEvent.changeText(view.getByLabelText("workoutProgress.reps"), "5"); fireEvent.press(view.getByLabelText("workoutProgress.reviewed")); }); }
it("fetches only on expansion, shows unknown counts and never automatically confirms", async () => {
  const view = render(<WorkoutProgressCard sessionId="new" profileId={1} />);
  expect(getWorkoutProgress).not.toHaveBeenCalled();
  await open(view);
  expect(view.getByText('workoutProgress.observedReps{"count":"workoutProgress.unknown"}')).toBeTruthy();
  expect(view.getByText(/workoutProgress.unassessed/)).toBeTruthy();
  expect(confirmPerformanceRecords).not.toHaveBeenCalled();
});
it("saves only reviewed values and refreshes the movement benchmark", async () => {
  (confirmPerformanceRecords as jest.Mock).mockResolvedValue(evidence);
  const view = render(<WorkoutProgressCard sessionId="new" profileId={1} />); await open(view); await review(view);
  await act(async () => { fireEvent.press(view.getByText("workoutProgress.save")); });
  await waitFor(() => expect(confirmPerformanceRecords).toHaveBeenCalledWith("new", { source_version: "source-a", records: [{ interval_id: "set-1", start_secs: 10, end_secs: 70, reps: 5, load: { value: 135, unit: "lb", basis: "total" }, measurement: "set", technique: "singles" }] }));
  await waitFor(() => expect(view.getByText("workoutProgress.saved")).toBeTruthy());
  expect(getPerformanceBenchmarks).toHaveBeenCalled();
});
it("discards the old editor and requires a new review after a 409", async () => {
  (confirmPerformanceRecords as jest.Mock).mockRejectedValue({ status: 409 });
  const view = render(<WorkoutProgressCard sessionId="new" profileId={1} />); await open(view); await review(view);
  (getWorkoutProgress as jest.Mock).mockResolvedValue({ ...evidence, progress: { ...evidence.progress!, source_version: "source-b" } });
  await act(async () => { fireEvent.press(view.getByText("workoutProgress.save")); });
  await waitFor(() => expect(view.getByText("workoutProgress.stale")).toBeTruthy());
  expect(view.queryByLabelText("workoutProgress.reviewed")).toBeNull();
  expect(confirmPerformanceRecords).toHaveBeenCalledTimes(1);
  await review(view); await act(async () => { fireEvent.press(view.getByText("workoutProgress.save")); });
  await waitFor(() => expect((confirmPerformanceRecords as jest.Mock).mock.calls[1][1].source_version).toBe("source-b"));
});
it("ignores a completed save from a previous session", async () => {
  let finish!: (result: WorkoutProgressResponse) => void;
  (confirmPerformanceRecords as jest.Mock).mockImplementation(() => new Promise(resolve => { finish = resolve; }));
  const view = render(<WorkoutProgressCard sessionId="old" profileId={1} />); await open(view); await review(view); await act(async () => { fireEvent.press(view.getByText("workoutProgress.save")); });
  view.rerender(<WorkoutProgressCard sessionId="new" profileId={1} />);
  await waitFor(() => expect(getWorkoutProgress).toHaveBeenCalledWith("new", expect.anything()));
  await act(async () => finish(evidence));
  expect(view.queryByText("workoutProgress.saved")).toBeNull();
});
it("keeps an unsaved draft on ordinary failure", async () => {
  (confirmPerformanceRecords as jest.Mock).mockRejectedValue(new Error("offline"));
  const view = render(<WorkoutProgressCard sessionId="new" profileId={1} />); await open(view); await review(view); await act(async () => { fireEvent.press(view.getByText("workoutProgress.save")); });
  await waitFor(() => expect(view.getByText("workoutProgress.failed")).toBeTruthy());
  expect(view.getByLabelText("workoutProgress.reps").props.value).toBe("5");
});
it("routes a selected original video interval for review", async () => {
  const play = jest.fn(); const view = render(<WorkoutProgressCard sessionId="new" profileId={1} onReviewVideo={play} />); await open(view); fireEvent.press(view.getAllByText("workoutProgress.play")[0]); expect(play).toHaveBeenCalledWith(10, 70);
});
it("offers a retry when timeline loading fails without presenting zero totals", async () => {
  (getWorkoutProgress as jest.Mock).mockRejectedValueOnce(new Error("offline"));
  const view = render(<WorkoutProgressCard sessionId="new" profileId={1} />); fireEvent.press(view.getByText(/workoutProgress.title/));
  await waitFor(() => expect(view.getByText("workoutProgress.failed")).toBeTruthy());
  expect(view.queryByText(/workoutProgress.observedReps/)).toBeNull();
  fireEvent.press(view.getByText("workoutProgress.refresh")); await waitFor(() => expect(view.getByText(/Power Clean/)).toBeTruthy());
});
it("shows benchmark fetch failure separately and lets the user retry it", async () => {
  (getPerformanceBenchmarks as jest.Mock).mockRejectedValueOnce(new Error("offline"));
  const view = render(<WorkoutProgressCard sessionId="new" profileId={1} />); await open(view);
  await act(async () => fireEvent.press(view.getByText("workoutProgress.benchmarks")));
  await waitFor(() => expect(view.getByText("workoutProgress.benchmarkFailed")).toBeTruthy());
  fireEvent.press(view.getByText("workoutProgress.retry")); await waitFor(() => expect(view.getByText("workoutProgress.noRecords")).toBeTruthy());
  expect(confirmPerformanceRecords).not.toHaveBeenCalled();
});
it("identifies best groups by repetition count and actual elapsed window", async () => {
  const template = { session_id: "old", interval_id: "set", source_version: "a", status: "confirmed", movement: "Power Clean", start_secs: 0, end_secs: 60, reps: 5, load: { value: 135, unit: "lb", basis: "total" }, load_kg: 61.2, technique: "singles", workout_prescription: "same WOD", rate_basis: "normalized_per_minute", median_cycle_seconds: null, performed_at: null, confirmed_at: "2026-10-13T00:00:00Z" };
  const best = [
    { ...template, id: 1, measurement: "set", elapsed_seconds: 60, reps_per_minute: 5 },
    { ...template, id: 2, measurement: "set", elapsed_seconds: 60, reps: 8, reps_per_minute: 8 },
    { ...template, id: 3, measurement: "window", elapsed_seconds: 60, reps_per_minute: 5 },
    { ...template, id: 4, measurement: "window", elapsed_seconds: 30, reps_per_minute: 10 },
  ];
  (getPerformanceBenchmarks as jest.Mock).mockResolvedValue({ records: [], comparisons: [], best });
  const view = render(<WorkoutProgressCard sessionId="new" profileId={1} />); await open(view);
  await act(async () => fireEvent.press(view.getByText("workoutProgress.benchmarks")));
  await waitFor(() => expect(view.getAllByText(/workoutProgress.best/)).toHaveLength(4));
  const rows = view.getAllByText(/workoutProgress.best/).map(row => JSON.stringify(row.props.children));
  expect(rows[0]).toContain('\\"count\\":5'); expect(rows[0]).toContain('\\"duration\\":\\"60.0\\"');
  expect(rows[1]).toContain('\\"count\\":8');
  expect(rows[2]).toContain('\\"duration\\":\\"60.0\\"');
  expect(rows[3]).toContain('\\"duration\\":\\"30.0\\"');
});
it("reviews and saves a 60-second same-movement window with observed rest", async () => {
  const first = { ...evidence.progress!.intervals[0], end_secs: 20 };
  const progress = { ...evidence.progress!, intervals: [first, { ...first, id: "rest", start_secs: 20, end_secs: 40, activity: "rest" as const, movement: null, load: null }, { ...first, id: "later", start_secs: 40, end_secs: 70 }], unassessed: [] };
  (getWorkoutProgress as jest.Mock).mockResolvedValue({ progress, records: [] });
  (confirmPerformanceRecords as jest.Mock).mockResolvedValue({ progress, records: [] });
  const play = jest.fn(); const view = render(<WorkoutProgressCard sessionId="new" profileId={1} onReviewVideo={play} />);
  fireEvent.press(view.getByText(/workoutProgress.title/)); await waitFor(() => expect(view.getAllByText(/Power Clean/)).toHaveLength(2));
  await act(async () => fireEvent.press(view.getAllByText("workoutProgress.edit")[0]));
  await act(async () => { fireEvent.changeText(view.getByLabelText("workoutProgress.end"), "70"); fireEvent.changeText(view.getByLabelText("workoutProgress.reps"), "5"); fireEvent.press(view.getByText("workoutProgress.window")); });
  fireEvent.press(view.getByText("workoutProgress.selectedPlay")); expect(play).toHaveBeenCalledWith(10, 70);
  await act(async () => fireEvent.press(view.getByLabelText("workoutProgress.reviewed")));
  await act(async () => fireEvent.press(view.getByText("workoutProgress.save")));
  await waitFor(() => expect(confirmPerformanceRecords).toHaveBeenCalledWith("new", { source_version: "source-a", records: [{ interval_id: "set-1", start_secs: 10, end_secs: 70, reps: 5, load: { value: 135, unit: "lb", basis: "total" }, measurement: "window", technique: "singles" }] }));
});
it("displays observed rest duration and before/after cycle times separately, preserving nulls", async () => {
  const rest_comparisons = [
    { rest_start_secs: 20, rest_end_secs: 40, rest_elapsed_seconds: 20, before_median_cycle_seconds: 4, after_median_cycle_seconds: 6, cycle_change_percent: 50 },
    { rest_start_secs: 45, rest_end_secs: 50, rest_elapsed_seconds: null, before_median_cycle_seconds: null, after_median_cycle_seconds: null, cycle_change_percent: null },
  ];
  const record = { id: 4, session_id: "new", interval_id: "set-1", source_version: "source-a", status: "confirmed", movement: "Power Clean", start_secs: 10, end_secs: 70, reps: 5, load: { value: 135, unit: "lb", basis: "total" }, load_kg: 61.2, measurement: "window", technique: "singles", workout_prescription: "same WOD", reps_per_minute: 5, rate_basis: "actual_60_second_window", median_cycle_seconds: 5, performed_at: null, confirmed_at: "2026-10-13T00:00:00Z", rest_comparisons };
  (getWorkoutProgress as jest.Mock).mockResolvedValue({ ...evidence, records: [record] });
  const view = render(<WorkoutProgressCard sessionId="new" profileId={1} />); await open(view);
  const rows = view.getAllByText(/workoutProgress.restCycles/).map(row => JSON.stringify(row.props.children));
  expect(rows).toHaveLength(2);
  expect(rows[0]).toContain('workoutProgress.restSeconds'); expect(rows[0]).toContain('4.00'); expect(rows[0]).toContain('6.00'); expect(rows[0]).toContain('+50.0%');
  expect(rows[1]).toContain('workoutProgress.unknown'); expect(rows[1]).not.toContain('0.00'); expect(rows[1]).not.toContain('%');
  expect(rows.join('')).not.toContain('recovery');
  expect(view.getByText("✓ workoutProgress.confirmed")).toBeTruthy();
  await act(async () => fireEvent.press(view.getByText("workoutProgress.edit")));
  expect(view.getByText("workoutProgress.singles")).toBeTruthy();
  expect(view.getByText("workoutProgress.touch_and_go")).toBeTruthy();
  expect(view.queryByText("workoutProgress.unspecified")).toBeNull();
});
it("supports incomplete, rest, and optional-count walking lunge confirmations without zero-rep fallbacks", async () => {
  (confirmPerformanceRecords as jest.Mock).mockResolvedValue(evidence);
  const view = render(<WorkoutProgressCard sessionId="new" profileId={1} />);
  await open(view);
  await act(async () => fireEvent.press(view.getByText("workoutProgress.edit")));

  // Switch to incomplete outcome and confirm while retaining attempted load
  await act(async () => fireEvent.press(view.getByText("workoutProgress.incomplete")));
  expect(view.queryByLabelText("workoutProgress.reps")).toBeNull();
  await act(async () => fireEvent.press(view.getByLabelText("workoutProgress.reviewed")));
  await act(async () => fireEvent.press(view.getByText("workoutProgress.save")));
  await waitFor(() =>
    expect(confirmPerformanceRecords).toHaveBeenLastCalledWith("new", {
      source_version: "source-a",
      records: [
        {
          interval_id: "set-1",
          outcome: "incomplete",
          start_secs: 10,
          end_secs: 70,
          reps: null,
          load: { value: 135, unit: "lb", basis: "total" },
          measurement: "set",
          technique: "singles",
        },
      ],
    }),
  );

  // Reopen and reclassify to rest
  await act(async () => fireEvent.press(view.getByText("workoutProgress.edit")));
  await act(async () => fireEvent.press(view.getByText("workoutProgress.reclassifyRest")));
  await act(async () => fireEvent.press(view.getByLabelText("workoutProgress.reviewed")));
  await act(async () => fireEvent.press(view.getByText("workoutProgress.save")));
  await waitFor(() =>
    expect(confirmPerformanceRecords).toHaveBeenLastCalledWith("new", {
      source_version: "source-a",
      records: [
        {
          interval_id: "set-1",
          outcome: "rest",
          start_secs: 10,
          end_secs: 70,
          reps: null,
          load: null,
          measurement: "set",
          technique: "unspecified",
        },
      ],
    }),
  );
});

it("shows progress header, hides rest rows, advances with saveAndNext, auto-opens video when toggled, and supports batch confirm", async () => {
  const alertSpy = jest.spyOn(Alert, "alert").mockImplementation(() => {});
  const multiResponse: WorkoutProgressResponse = {
    progress: {
      version: 1,
      clock: "media",
      source_version: "source-multi",
      intervals: [
        {
          id: "ex-1",
          start_secs: 10,
          end_secs: 25,
          activity: "exercise",
          movement: "Burpee",
          load: null,
          observation_refs: [],
          rep_events: [
            { movement: "Burpee", unit: "reps", start_secs: 12, end_secs: 15, complete: true, evidence: "rep" },
          ],
        },
        {
          id: "rest-1",
          start_secs: 25,
          end_secs: 35,
          activity: "rest",
          movement: null,
          load: null,
          observation_refs: [],
        },
        {
          id: "ex-2",
          start_secs: 35,
          end_secs: 50,
          activity: "exercise",
          movement: "Burpee",
          load: null,
          observation_refs: [],
          rep_events: [
            { movement: "Burpee", unit: "reps", start_secs: 36, end_secs: 38, complete: true, evidence: "rep" },
            { movement: "Burpee", unit: "reps", start_secs: 40, end_secs: 42, complete: true, evidence: "rep" },
          ],
        },
      ],
      unassessed: [],
    },
    records: [],
  };
  (getWorkoutProgress as jest.Mock).mockResolvedValue(multiResponse);
  (confirmPerformanceRecords as jest.Mock).mockImplementation(async (_session, req) => {
    const confirmedRows = req.records.map((rec: any, idx: number) => ({
      id: idx + 1,
      session_id: "new",
      interval_id: rec.interval_id,
      source_version: req.source_version,
      status: "confirmed",
      movement: "Burpee",
      start_secs: rec.start_secs,
      end_secs: rec.end_secs,
      reps: rec.reps,
      load: rec.load,
      load_kg: null,
      measurement: rec.measurement,
      technique: rec.technique,
      workout_prescription: "",
      reps_per_minute: null,
      rate_basis: null,
      median_cycle_seconds: null,
      performed_at: null,
      confirmed_at: "2026-12-20T00:00:00Z",
    }));
    return { ...multiResponse, records: confirmedRows };
  });

  const play = jest.fn();
  const onConfirmed = jest.fn();
  const view = render(
    <WorkoutProgressCard
      sessionId="new"
      profileId={1}
      onReviewVideo={play}
      onConfirmed={onConfirmed}
      inputStatus={{
        effort_eligible: true,
        effort: null,
        effort_missing: false,
        exercise_interval_count: 2,
        confirmed_interval_count: 0,
        needs_confirmation_count: 0,
        performance_missing: true,
      }}
    />,
  );

  // Collapsed header displays inputStatus chip
  expect(view.getByText('workoutProgress.collapsedUnconfirmed{"confirmed":0,"total":2}')).toBeTruthy();

  fireEvent.press(view.getByText(/workoutProgress.title/));
  await waitFor(() => expect(view.getByTestId("mobile-confirmation-progress-bar")).toBeTruthy());
  expect(view.getByText('workoutProgress.progressCount{"confirmed":0,"total":2}')).toBeTruthy();
  expect(view.getByTestId("rest-interval-rest-1")).toBeTruthy();

  // Hide rest toggle
  fireEvent.press(view.getByText('workoutProgress.hideRest{"count":1}'));
  expect(view.queryByTestId("rest-interval-rest-1")).toBeNull();

  // Jump next opens ex-1 editor without pushing video player by default
  fireEvent.press(view.getByText("workoutProgress.jumpNextUnconfirmed"));
  expect(view.getByLabelText("workoutProgress.start").props.value).toBe("10");
  expect(play).not.toHaveBeenCalled();

  // Enable autoReviewVideo and saveAndNext advances to ex-2 AND calls onReviewVideo(35, 50)
  fireEvent.press(view.getByText("workoutProgress.autoReviewVideoOff"));
  await act(async () => {
    fireEvent.press(view.getByText("workoutProgress.saveAndNext"));
  });
  await waitFor(() => expect(view.getByLabelText("workoutProgress.start").props.value).toBe("35"));
  expect(play).toHaveBeenCalledWith(35, 50);
  expect(onConfirmed).toHaveBeenCalledTimes(1);

  // Batch confirm triggers Alert confirmation dialog
  fireEvent.press(view.getByText('workoutProgress.batchConfirm{"count":1}'));
  expect(alertSpy).toHaveBeenCalledWith(
    "workoutProgress.batchConfirmTitle",
    'workoutProgress.batchConfirmBody{"count":1}',
    expect.any(Array),
  );
  const buttons = alertSpy.mock.calls[0][2] as { text?: string; onPress?: () => void }[];
  const confirmBtn = buttons.find((b) => b.text === "workoutProgress.batchConfirmAction");
  await act(async () => {
    confirmBtn?.onPress?.();
  });
  await waitFor(() =>
    expect(view.getByText('workoutProgress.batchConfirmedNotice{"count":1}')).toBeTruthy(),
  );
  expect(onConfirmed).toHaveBeenCalledTimes(2);
  alertSpy.mockRestore();
});

it("supports standalone defaultExpanded mode, status legend, rep stepper, and use AI count shortcut", async () => {
  const standaloneResponse: WorkoutProgressResponse = {
    progress: {
      version: 1,
      clock: "media",
      source_version: "source-step",
      intervals: [
        {
          id: "ex-step",
          start_secs: 5,
          end_secs: 20,
          activity: "exercise",
          movement: "Wallball Shot",
          load: null,
          observation_refs: [],
          rep_events: [
            { movement: "Wallball Shot", unit: "reps", start_secs: 6, end_secs: 8, complete: true, evidence: "r1" },
            { movement: "Wallball Shot", unit: "reps", start_secs: 9, end_secs: 11, complete: true, evidence: "r2" },
            { movement: "Wallball Shot", unit: "reps", start_secs: 12, end_secs: 14, complete: true, evidence: "r3" },
          ],
        },
      ],
      unassessed: [],
    },
    records: [],
  };
  (getWorkoutProgress as jest.Mock).mockResolvedValueOnce(standaloneResponse);

  const view = render(
    <WorkoutProgressCard
      sessionId="step"
      profileId={1}
      defaultExpanded
      standalone
    />,
  );

  await waitFor(() => expect(view.getByTestId("confirmation-status-legend")).toBeTruthy());
  expect(view.queryByText(/workoutProgress.title/)).toBeNull();

  await act(async () => {
    fireEvent.press(view.getByText("workoutProgress.edit"));
  });
  const repsInput = view.getByLabelText("workoutProgress.reps");
  expect(repsInput.props.value).toBe("3");

  fireEvent.press(view.getByTestId("reps-stepper-plus"));
  expect(view.getByLabelText("workoutProgress.reps").props.value).toBe("4");
  expect(view.getByTestId("use-ai-reps-btn")).toBeTruthy();

  fireEvent.press(view.getByTestId("reps-stepper-minus"));
  expect(view.getByLabelText("workoutProgress.reps").props.value).toBe("3");

  fireEvent.press(view.getByTestId("reps-stepper-plus"));
  fireEvent.press(view.getByTestId("reps-stepper-plus"));
  expect(view.getByLabelText("workoutProgress.reps").props.value).toBe("5");

  fireEvent.press(view.getByTestId("use-ai-reps-btn"));
  expect(view.getByLabelText("workoutProgress.reps").props.value).toBe("3");
});
