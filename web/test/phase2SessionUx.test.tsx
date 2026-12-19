jest.mock("react", () => jest.requireActual("../../node_modules/react"));
jest.mock("../src/api/history", () => ({
  historyApi: {
    getWorkoutProgress: jest.fn(),
    confirmPerformanceRecords: jest.fn(),
    getPerformanceBenchmarks: jest.fn(),
  },
}));

import { createElement } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import type {
  AnalysisResult,
  ChunkAnalysisResult,
  SensorTimelineResponse,
} from "../src/api/history";
import { historyApi } from "../src/api/history";
import {
  extractLeadCoaching,
  formatSessionTitle,
  selectRepresentativeHighlights,
} from "../src/history/sessionPresentation";
import { buildBatchConfirmableRecords } from "../src/history/workoutProgressBatch";
import { WorkoutProgressPanel } from "../src/history/components/WorkoutProgressPanel";
import { GuidanceTimeline } from "../src/history/components/GuidanceTimeline";
import { ChunkMetricsChart } from "../src/history/components/ChunkMetricsChart";
import { SensorTimelinePanel } from "../src/history/components/SensorTimelinePanel";
import type {
  PerformanceRecord,
  WorkoutProgress,
  WorkoutProgressResponse,
} from "../../shared/workoutProgress";

const { act, create } = require("react-test-renderer");
const flush = () => new Promise((resolve) => setTimeout(resolve, 20));

function plainText(node: any): string {
  if (typeof node === "string" || typeof node === "number") return String(node);
  if (Array.isArray(node)) return node.map(plainText).join("");
  if (node && typeof node === "object" && "children" in node) {
    return plainText(node.children);
  }
  return "";
}

describe("phase 2 session UX helpers and panels", () => {
  const originalWindow = Object.getOwnPropertyDescriptor(globalThis, "window");

  afterEach(() => {
    jest.clearAllMocks();
    if (originalWindow) {
      Object.defineProperty(globalThis, "window", originalWindow);
    } else {
      delete (globalThis as { window?: unknown }).window;
    }
  });

  it("formats session titles, coaching takeaways, and representative highlights cleanly", () => {
    const titleFromWod = formatSessionTitle({
      sessionId: "WOD-20261218-01ABC",
      workoutType: "wod",
      wodDescription: "AMRAP 15m: 19 Wallball + 19 Cal Row\nRest as needed",
      movementHints: ["Wallball Shot", "Row"],
      dateStr: "2026-12-18T09:30:00Z",
    });
    expect(titleFromWod.title).toBe("AMRAP 15m: 19 Wallball + 19 Cal Row");
    expect(titleFromWod.subtitle).toContain("본운동");

    const titleFromHints = formatSessionTitle({
      sessionId: "P1-WARMUP-2026-12-18-09-00",
      movementHints: ["Wallball Shot", "Row", "Wallball Shot"],
      dateStr: "2026-12-18T09:00:00Z",
    });
    expect(titleFromHints.title).toBe("Wallball Shot · Row");
    expect(titleFromHints.subtitle).toContain("준비운동");

    const fallbackTitle = formatSessionTitle({
      sessionId: "ACCESSORY-20261218-01ABC",
    });
    expect(fallbackTitle.title).toBe("보조운동");

    const completedAnalysis = {
      status: "COMPLETED",
      output: "{}",
      analysis_summary: {
        result: {
          overview: "**후반**에 `월볼` 세트가 더 자주 끊겼어요. 다음엔 초반 페이스를 조절해보세요.",
        },
      },
    } as AnalysisResult;
    expect(extractLeadCoaching(completedAnalysis)).toBe(
      "후반에 월볼 세트가 더 자주 끊겼어요.",
    );
    expect(
      extractLeadCoaching({ ...completedAnalysis, status: "PROCESSING" }),
    ).toBeNull();

    const picks = selectRepresentativeHighlights(
      [
        { startSeconds: 30, endSeconds: 40, startLabel: "0:30", endLabel: "0:40", type: "best_form", movement: "Row" },
        { startSeconds: 613, endSeconds: 625, startLabel: "10:13", endLabel: "10:25", type: "worst_form", movement: "Wallball Shot" },
        { startSeconds: 684, endSeconds: 695, startLabel: "11:24", endLabel: "11:35", type: "fatigue_point", movement: "Wallball Shot" },
      ],
      2,
    );
    expect(picks.map((h) => h.startLabel)).toEqual(["10:13", "11:24"]);
  });

  it("selects only non-overlapping, valid, unambiguous intervals for batch confirmation", () => {
    const progress: WorkoutProgress = {
      version: 1,
      clock: "media",
      source_version: "v1",
      intervals: [
        // Bodyweight -> valid
        {
          id: "i1",
          start_secs: 10,
          end_secs: 30,
          activity: "exercise",
          movement: "Burpee",
          load: null,
          observation_refs: [],
          rep_events: [
            { movement: "Burpee", unit: "reps", start_secs: 12, end_secs: 15, complete: true, evidence: "rep" },
          ],
        },
        // Already confirmed -> skip
        {
          id: "i2",
          start_secs: 40,
          end_secs: 60,
          activity: "exercise",
          movement: "Burpee",
          load: null,
          observation_refs: [],
          rep_events: [],
        },
        // Weighted without load or single WOD load -> unresolved -> skip
        {
          id: "i3",
          start_secs: 70,
          end_secs: 90,
          activity: "exercise",
          movement: "Power Clean",
          load: null,
          observation_refs: [],
          rep_events: [],
        },
        // Incomplete rep with 0 complete -> skip
        {
          id: "i4",
          start_secs: 100,
          end_secs: 110,
          activity: "exercise",
          movement: "Burpee",
          load: null,
          observation_refs: [],
          rep_events: [
            { movement: "Burpee", unit: "reps", start_secs: 102, end_secs: 105, complete: false, evidence: "fail" },
          ],
        },
        // Overlaps confirmed i2 -> skip
        {
          id: "i5",
          start_secs: 55,
          end_secs: 65,
          activity: "exercise",
          movement: "Burpee",
          load: null,
          observation_refs: [],
          rep_events: [],
        },
        // Weighted with explicit load -> valid
        {
          id: "i6",
          start_secs: 120,
          end_secs: 140,
          activity: "exercise",
          movement: "Wallball Shot",
          load: { value: 20, unit: "lb", basis: "total" },
          observation_refs: [],
          rep_events: [
            { movement: "Wallball Shot", unit: "reps", start_secs: 122, end_secs: 124, complete: true, evidence: "rep" },
          ],
        },
      ],
      unassessed: [],
    };
    const confirmed: PerformanceRecord[] = [
      {
        id: 1,
        session_id: "s1",
        interval_id: "i2",
        source_version: "v1",
        status: "confirmed",
        movement: "Burpee",
        start_secs: 40,
        end_secs: 60,
        reps: 5,
        load: null,
        load_kg: null,
        measurement: "set",
        technique: "singles",
        workout_prescription: "",
        reps_per_minute: null,
        rate_basis: null,
        median_cycle_seconds: null,
        performed_at: null,
        confirmed_at: "2026-12-18T00:00:00Z",
      },
    ];

    const batch = buildBatchConfirmableRecords(progress, confirmed);
    expect(batch.map((r) => r.interval_id)).toEqual(["i1", "i6"]);
    expect(batch[0].reps).toBe(1);
    expect(batch[1].load).toEqual({ value: 20, unit: "lb", basis: "total" });
  });

  it("supports sticky progress header, jump-to-next, rest hiding, and batch confirm in WorkoutProgressPanel", async () => {
    const confirmMock = jest.fn(() => true);
    Object.defineProperty(globalThis, "window", {
      configurable: true,
      writable: true,
      value: { confirm: confirmMock },
    });

    const data: WorkoutProgressResponse = {
      progress: {
        version: 1,
        clock: "media",
        source_version: "src-1",
        intervals: [
          {
            id: "ex-1",
            start_secs: 10,
            end_secs: 20,
            activity: "exercise",
            movement: "Burpee",
            load: null,
            observation_refs: [],
            rep_events: [
              { movement: "Burpee", unit: "reps", start_secs: 11, end_secs: 13, complete: true, evidence: "rep" },
            ],
          },
          {
            id: "rest-1",
            start_secs: 20,
            end_secs: 30,
            activity: "rest",
            movement: null,
            load: null,
            observation_refs: [],
          },
          {
            id: "ex-2",
            start_secs: 30,
            end_secs: 45,
            activity: "exercise",
            movement: "Burpee",
            load: null,
            observation_refs: [],
            rep_events: [
              { movement: "Burpee", unit: "reps", start_secs: 31, end_secs: 33, complete: true, evidence: "rep" },
              { movement: "Burpee", unit: "reps", start_secs: 35, end_secs: 37, complete: true, evidence: "rep" },
            ],
          },
        ],
        unassessed: [],
      },
      records: [],
    };
    (historyApi.getWorkoutProgress as jest.Mock).mockResolvedValue(data);
    (historyApi.getPerformanceBenchmarks as jest.Mock).mockResolvedValue({
      records: [],
      comparisons: [],
      best: [],
    });
    (historyApi.confirmPerformanceRecords as jest.Mock).mockResolvedValue({
      ...data,
      records: [
        {
          id: 1,
          session_id: "s1",
          interval_id: "ex-1",
          source_version: "src-1",
          status: "confirmed",
          movement: "Burpee",
          start_secs: 10,
          end_secs: 20,
          reps: 1,
          load: null,
          load_kg: null,
          measurement: "set",
          technique: "singles",
          workout_prescription: "",
          reps_per_minute: null,
          rate_basis: null,
          median_cycle_seconds: null,
          performed_at: null,
          confirmed_at: "2026-12-18T00:00:00Z",
        },
        {
          id: 2,
          session_id: "s1",
          interval_id: "ex-2",
          source_version: "src-1",
          status: "confirmed",
          movement: "Burpee",
          start_secs: 30,
          end_secs: 45,
          reps: 2,
          load: null,
          load_kg: null,
          measurement: "set",
          technique: "singles",
          workout_prescription: "",
          reps_per_minute: null,
          rate_basis: null,
          median_cycle_seconds: null,
          performed_at: null,
          confirmed_at: "2026-12-18T00:00:00Z",
        },
      ],
    });

    const client = new QueryClient({
      defaultOptions: { queries: { retry: false, gcTime: Infinity } },
    });

    const seekMock = jest.fn();
    let tree: ReturnType<typeof create>;
    await act(async () => {
      tree = create(
        createElement(
          QueryClientProvider,
          { client },
          createElement(WorkoutProgressPanel, {
            sessionId: "s1",
            profileId: 1,
            isOriginal: true,
            seek: seekMock,
          }),
        ),
        {
          createNodeMock: () => ({ focus: jest.fn(), scrollIntoView: jest.fn() }),
        },
      );
    });
    await act(async () => {
      await flush();
    });

    const bar = tree!.root.findByProps({ "data-testid": "confirmation-progress-bar" });
    const barText = bar.findAllByType("span").map((s: any) => s.children.join("")).join(" ");
    expect(barText).toContain("확정 진행률 0/2");
    expect(tree!.root.findAllByType("input")).toHaveLength(0);
    expect(tree!.root.findAllByProps({ "data-testid": "rest-interval-rest-1" })).toHaveLength(1);

    // Toggle hide rest
    const hideRestBtn = tree!.root
      .findAllByType("button")
      .find((b: any) => b.children.join("") === "휴식 숨기기 (1)");
    expect(hideRestBtn).toBeDefined();
    await act(async () => hideRestBtn.props.onClick());
    expect(tree!.root.findAllByProps({ "data-testid": "rest-interval-rest-1" })).toHaveLength(0);

    // Jump to next unconfirmed opens ex-1 editor
    const jumpBtn = tree!.root
      .findAllByType("button")
      .find((b: any) => b.children.join("") === "다음 미확정으로 이동");
    await act(async () => jumpBtn.props.onClick());
    expect(tree!.root.findAllByProps({ "data-testid": "performance-editor" })).toHaveLength(1);
    expect(seekMock).toHaveBeenCalledWith(10);

    // Batch confirm
    const batchBtn = tree!.root
      .findAllByType("button")
      .find((b: any) => b.children.join("") === "관찰 구간 일괄 확정 (2)");
    expect(batchBtn).toBeDefined();
    await act(async () => batchBtn.props.onClick());
    await act(async () => {
      await flush();
    });

    expect(confirmMock).toHaveBeenCalledTimes(1);
    expect(historyApi.confirmPerformanceRecords).toHaveBeenCalledWith("s1", {
      source_version: "src-1",
      records: [
        expect.objectContaining({ interval_id: "ex-1", reps: 1, load: null }),
        expect.objectContaining({ interval_id: "ex-2", reps: 2, load: null }),
      ],
    });
    const updatedBarText = tree!.root
      .findByProps({ "data-testid": "confirmation-progress-bar" })
      .findAllByType("span")
      .map((s: any) => s.children.join(""))
      .join(" ");
    expect(updatedBarText).toContain("확정 진행률 2/2");

    await act(async () => tree!.unmount());
    client.clear();
  });

  it("guards non-original and unverified seeks in GuidanceTimeline and paginates ChunkMetricsChart", async () => {
    const onSeek = jest.fn();
    const chunks: ChunkAnalysisResult[] = Array.from({ length: 12 }, (_, idx) => ({
      id: idx + 1,
      session_id: "s1",
      profile_id: 1,
      status: "COMPLETED",
      exercise_type: idx === 11 ? "Row" : "Wallball Shot",
      output: JSON.stringify({ coaching_feedback: `코칭 ${idx + 1}` }),
      start_secs: idx * 10,
      end_secs: (idx + 1) * 10,
      media_start_secs: idx === 11 ? null : idx * 10,
      media_end_secs: idx === 11 ? null : (idx + 1) * 10,
      heart_rate_bpm: 150,
      created_at: "2026-12-18T00:00:00Z",
    }));

    let tree: ReturnType<typeof create>;
    await act(async () => {
      tree = create(
        createElement(GuidanceTimeline, {
          chunks,
          currentTime: 0,
          feedbackByChunk: new Map(),
          selectedReanalysisChunkIds: new Set<number>(),
          bulkRunStatusByChunk: new Map(),
          reanalysisBusy: false,
          reanalysisSelectionLimitReached: false,
          isOriginal: false,
          canSeek: true,
          onSeek,
          onInspect: jest.fn(),
          onCorrect: jest.fn(),
          onReanalyze: jest.fn(),
          onToggleReanalysisSelection: jest.fn(),
        }),
      );
    });

    // Shows 5 preview rows by default, none seekable when isOriginal is false
    expect(tree!.root.findAllByType("li")).toHaveLength(5);
    expect(JSON.stringify(tree!.toJSON())).toContain("원본 영상에서 확인 가능");
    const firstSeekBtn = tree!.root
      .findAllByType("button")
      .find((b: any) => b.children.join("") === "원본 영상에서 확인 가능");
    expect(firstSeekBtn.props.disabled).toBe(true);

    // Expand all 12 chunks and enable isOriginal
    await act(async () => {
      tree!.update(
        createElement(GuidanceTimeline, {
          chunks,
          currentTime: 0,
          feedbackByChunk: new Map(),
          selectedReanalysisChunkIds: new Set<number>(),
          bulkRunStatusByChunk: new Map(),
          reanalysisBusy: false,
          reanalysisSelectionLimitReached: false,
          isOriginal: true,
          canSeek: true,
          onSeek,
          onInspect: jest.fn(),
          onCorrect: jest.fn(),
          onReanalyze: jest.fn(),
          onToggleReanalysisSelection: jest.fn(),
        }),
      );
    });
    const showAllBtn = tree!.root
      .findAllByType("button")
      .find((b: any) => b.children.join("") === "전체 12개 구간 보기");
    await act(async () => showAllBtn.props.onClick());
    expect(tree!.root.findAllByType("li")).toHaveLength(12);
    expect(JSON.stringify(tree!.toJSON())).toContain("영상 위치 확인 불가");

    // Clicking verified row seeks
    const rowSeekBtn = tree!.root
      .findAllByType("button")
      .find((b: any) => b.children.join("") === "영상 이동");
    await act(async () => rowSeekBtn.props.onClick());
    expect(onSeek).toHaveBeenCalledWith(0);
    await act(async () => tree!.unmount());

    // ChunkMetricsChart defaults to 8 rows and expands to 12
    await act(async () => {
      tree = create(
        createElement(ChunkMetricsChart, {
          chunks,
          currentTime: 0,
          isOriginal: false,
          onSeek: jest.fn(),
        }),
      );
    });
    expect(plainText(tree!.toJSON())).toContain("8/12 표시");
    expect(plainText(tree!.toJSON())).toContain("원본 확인");
    const expandChartBtn = tree!.root
      .findAllByType("button")
      .find((b: any) => b.children.join("") === "전체 12개 구간 보기");
    await act(async () => expandChartBtn.props.onClick());
    expect(plainText(tree!.toJSON())).toContain("12/12 표시");
    await act(async () => tree!.unmount());
  });

  it("switches SensorTimelinePanel metric views between both, hr, and acc", async () => {
    const timelineResponse: SensorTimelineResponse = {
      status: "completed",
      timeline: {
        schema_version: 1,
        clock: "capture_clock",
        bucket_ms: 1000,
        duration_ms: 5000,
        source: {
          sensor_version: "1",
          request_id: "r1",
          source_generation: "1",
          hr_calculation_version: 2,
        },
        points: [0, 1000, 2000].map((start) => ({
          start_ms: start,
          end_ms: start + 1000,
          heart_rate_bpm: { value: 140, status: "valid" },
          acc_magnitude_std_g: { value: 0.4, status: "valid" },
        })),
        gaps: [],
        pauses: [],
      },
      video_mapping: {
        kind: "merged",
        method: "chunk_linear",
        segments: [
          { capture_start_ms: 0, capture_end_ms: 5000, media_start_ms: 0, media_end_ms: 5000 },
        ],
      },
    };

    let tree: ReturnType<typeof create>;
    await act(async () => {
      tree = create(
        createElement(SensorTimelinePanel, {
          timelineResponse,
          isMergedVideo: true,
        }),
      );
    });

    const svg = () => tree!.root.findByType("svg");
    expect(svg().props.viewBox).toBe("0 0 800 290");

    const hrBtn = tree!.root
      .findAllByType("button")
      .find((b: any) => b.children.join("") === "심박수");
    await act(async () => hrBtn.props.onClick());
    expect(svg().props.viewBox).toBe("0 0 800 230");
    expect(JSON.stringify(tree!.toJSON())).toContain("심박수");
    expect(JSON.stringify(tree!.toJSON())).not.toContain("(g)");

    const accBtn = tree!.root
      .findAllByType("button")
      .find((b: any) => b.children.join("") === "움직임");
    await act(async () => accBtn.props.onClick());
    expect(svg().props.viewBox).toBe("0 0 800 230");
    expect(JSON.stringify(tree!.toJSON())).not.toContain("(bpm)");

    await act(async () => tree!.unmount());
  });
});
