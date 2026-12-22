jest.mock("react", () => jest.requireActual("../../node_modules/react"));
jest.mock("../src/history/components/AnalysisMarkdown", () => ({
  AnalysisOriginal: () => null,
}));
import { createElement } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { WODTrainingPanel } from "../src/history/components/WODTrainingPanel";
import { SessionReanalysisPanel } from "../src/history/components/SessionReanalysisPanel";
import { DEFAULT_SESSION_REANALYSIS_MODEL } from "../src/history/sessionReanalysisModel";
import {
  formatObservationCoveragePercent,
  formatStartTimestamp,
  formatUnobservedSeconds,
  isWodWorkout,
  parseStartTimestamp,
  suggestWODEffort,
} from "../../shared/wodTraining";
import { historyApi } from "../src/api/history";
jest.mock("../src/api/history", () => ({
  historyApi: {
    getWODTraining: jest.fn(),
    getWODTrainingLoad: jest.fn(),
    updateWODEffort: jest.fn(),
    listSessionReanalyses: jest.fn(),
    createSessionReanalysis: jest.fn(),
    getSessionReanalysis: jest.fn(),
    applySessionReanalysis: jest.fn(),
  },
}));
const { act, create } = require("react-test-renderer");
const score = { evaluation_version: 1, intensity: 80, overall: 85, wod_start: { seconds: 120, end_seconds: 1320, status: "confirmed", source: "video", evidence: "First visible burpee" } };
const training = { eligible: true, effort: 8, session_load: 160, score, wod_start: score.wod_start };
const windowData = { daily_average: 10, missing_effort: 0, missing_duration: 0 };
beforeEach(() => {
  jest.clearAllMocks();
  Object.defineProperty(global, "localStorage", { configurable: true, value: { getItem: jest.fn(() => null), setItem: jest.fn(), removeItem: jest.fn() } });
  Object.defineProperty(global, "crypto", { configurable: true, value: { randomUUID: () => "wod-request" } });
  Object.defineProperty(global, "window", { configurable: true, value: { confirm: jest.fn(() => true) } });
  (historyApi.getWODTraining as jest.Mock).mockResolvedValue(training);
  (historyApi.getWODTrainingLoad as jest.Mock).mockResolvedValue({ comparison: { seven: windowData, twenty_eight: windowData, change_percent: null, status: "collecting_baseline" }, missing_workout_time: 0 });
  (historyApi.listSessionReanalyses as jest.Mock).mockResolvedValue({
    runs: [],
    readiness: { can_create: true, active_chunk_runs: 0, video_available: true },
  });
});
async function mount(raw = JSON.stringify(score)) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: Infinity }, mutations: { retry: false, gcTime: Infinity } } });
  let tree: any;
  await act(async () => { tree = create(createElement(QueryClientProvider, { client }, createElement(WODTrainingPanel, { sessionId: "new", profileId: 1, scoreJSON: raw, currentTime: 135, isOriginal: true, seek: jest.fn() }))); });
  await act(async () => { await new Promise(resolve => setTimeout(resolve, 20)); });
  return { tree, client };
}
async function click(tree: any, label: string) {
  const button = tree.root.findAllByType("button").find((b: any) => b.children.join("") === label);
  expect(button).toBeDefined();
  await act(async () => { button.props.onClick(); });
  await act(async () => { await new Promise(resolve => setTimeout(resolve, 20)); });
}
it("parses and formats start timestamps in MM:SS, HH:MM:SS, and plain seconds", () => {
  expect(parseStartTimestamp("02:15")).toBe(135);
  expect(parseStartTimestamp("2:05.5")).toBe(125.5);
  expect(parseStartTimestamp("1:02:03")).toBe(3723);
  expect(parseStartTimestamp("135")).toBe(135);
  expect(parseStartTimestamp("135.4s")).toBe(135.4);
  expect(parseStartTimestamp("02:60")).toBeNull();
  expect(parseStartTimestamp("-5")).toBeNull();
  expect(parseStartTimestamp("abc")).toBeNull();
  expect(formatStartTimestamp(135)).toBe("02:15");
  expect(formatStartTimestamp(135.4)).toBe("02:15.4");
});
it("treats current and legacy non-WOD session IDs as non-WOD when workout_type is empty", () => {
  expect(isWodWorkout("WARMUP-20260407-01JQXYZ3K4M5N6P7Q8R9ABCDEF")).toBe(false);
  expect(isWodWorkout("P7-WARMUP-2025-02-01-07-30")).toBe(false);
  expect(isWodWorkout("p7-cooldown-2025-02-01-07-30")).toBe(false);
  expect(isWodWorkout("P7-WOD-2025-02-01-07-30")).toBe(true);
  expect(isWodWorkout("WOD-20260407-01JQXYZ3K4M5N6P7Q8R9ABCDEF")).toBe(true);
  expect(isWodWorkout("P7-WARMUP-2025-02-01-07-30", "wod")).toBe(true);
  expect(isWodWorkout("WOD-20260407-01JQXYZ3K4M5N6P7Q8R9ABCDEF", "accessory")).toBe(false);
});

it("hides controls and makes no API calls for historical WODs", async () => {
  const { tree, client } = await mount('{"intensity":80}');
  expect(tree.toJSON()).toBeNull();expect(historyApi.getWODTraining).not.toHaveBeenCalled();
  await act(() => tree.unmount());client.clear();
});
it("saves effort and refreshes the 7/28-day comparison", async () => {
  (historyApi.updateWODEffort as jest.Mock).mockResolvedValue({ ...training, effort: 4, session_load: 80 });
  const { tree, client } = await mount();
  await click(tree, "4");await click(tree, "Effort 저장");
  expect(historyApi.updateWODEffort).toHaveBeenCalledWith("new", 4);
  expect(historyApi.getWODTrainingLoad).toHaveBeenCalledTimes(2);
  await act(() => tree.unmount());client.clear();
});
it("allows effort changes but hides both WOD reanalysis actions when creation is paused", async () => {
  (historyApi.listSessionReanalyses as jest.Mock).mockResolvedValue({
    runs: [], readiness: { can_create: false, blocked_reason: "재분석 일시 중지" },
  });
  const { tree, client } = await mount();
  const labels = tree.root.findAllByType("button").map((node: any) => node.children.join(""));
  expect(labels).toContain("Effort 저장");
  expect(labels).not.toContain("시작 수정 후 재평가");
  expect(labels).not.toContain("자동 추정 복원");
  expect(JSON.stringify(tree.toJSON())).toContain("재분석 일시 중지");
  await act(() => tree.unmount());
  client.clear();
});
it("corrects from the original player and automatically applies the completed candidate once", async () => {
  (historyApi.createSessionReanalysis as jest.Mock).mockResolvedValue({ run_id: 17 });
  (historyApi.getSessionReanalysis as jest.Mock).mockResolvedValue({ id: 17, status: "COMPLETED" });
  (historyApi.applySessionReanalysis as jest.Mock).mockResolvedValue({ run_id: 17 });
  const { tree, client } = await mount();
  await click(tree, "현재 영상 위치 지정");await click(tree, "시작 수정 후 재평가");
  await act(async () => { await new Promise(resolve => setTimeout(resolve, 30)); });
  expect(historyApi.createSessionReanalysis).toHaveBeenCalledWith("new", "wod-request", undefined, undefined, undefined, 135);
  expect(historyApi.applySessionReanalysis).toHaveBeenCalledTimes(1);
  expect(historyApi.applySessionReanalysis).toHaveBeenCalledWith("new", 17);
  await act(() => tree.unmount());client.clear();
});
it("allows specifying start timestamp in SessionReanalysisPanel even when initial analysis has no v1 score", async () => {
  (historyApi.createSessionReanalysis as jest.Mock).mockResolvedValue({ run_id: 21, status: "QUEUED" });
  (historyApi.getSessionReanalysis as jest.Mock).mockResolvedValue({ id: 21, status: "QUEUED" });
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: Infinity }, mutations: { retry: false, gcTime: Infinity } } });
  let tree: any;
  await act(async () => {
    tree = create(
      createElement(
        QueryClientProvider,
        { client },
        createElement(SessionReanalysisPanel, {
          sessionId: "WOD-20261020-01M5BDXZ9KGNFRHZVRRWPKG5H0",
          chunkBatchReady: true,
          unconfirmedCandidateCount: 0,
          currentTime: 142.3,
          isOriginal: true,
        }),
      ),
    );
  });
  await act(async () => { await new Promise(resolve => setTimeout(resolve, 20)); });

  const startInput = tree.root.findAllByType("input").find((el: any) => el.props["aria-label"] === "운동 시작 타임스탬프");
  expect(startInput).toBeDefined();

  // Type MM:SS directly
  await act(async () => { startInput.props.onChange({ target: { value: "02:15" } }); });
  await click(tree, "Re-analyze whole workout (전체 재분석)");
  expect(historyApi.createSessionReanalysis).toHaveBeenCalledWith(
    "WOD-20261020-01M5BDXZ9KGNFRHZVRRWPKG5H0",
    "wod-request",
    undefined,
    DEFAULT_SESSION_REANALYSIS_MODEL,
    undefined,
    135,
  );

  // Capture from current video playback position (142.3s -> 02:22.3 -> 142.3s)
  await click(tree, "현재 영상 위치 가져오기");
  await click(tree, "Re-analyze whole workout (전체 재분석)");
  expect(historyApi.createSessionReanalysis).toHaveBeenLastCalledWith(
    "WOD-20261020-01M5BDXZ9KGNFRHZVRRWPKG5H0",
    "wod-request",
    undefined,
    DEFAULT_SESSION_REANALYSIS_MODEL,
    undefined,
    142.3,
  );

  await act(() => tree.unmount());
  client.clear();
});

it("suggests Effort from verified sensor hybrid intensity first and falls back to v1 AI intensity", () => {
  const validSensor: any = {
    status: "completed",
    processing_state: "COMPLETED",
    quality_status: "adequate",
    calculation_version: 3,
    applied: true,
    application_reason: "applied",
    hybrid: {
      hybrid_intensity: 86,
      valid_hybrid_seconds: 240,
      data_coverage: 0.9,
      quality_flags: [],
      calibration_version: "personal_chest_v1",
      algorithm_version: "v1",
    },
  };
  expect(suggestWODEffort(validSensor, JSON.stringify(score))).toEqual({
    effort: 9,
    source: "sensor",
    rawIntensity: 86,
  });

  // Low sensor coverage falls back to v1 AI intensity (80 -> 8)
  const lowCoverageSensor = {
    ...validSensor,
    hybrid: { ...validSensor.hybrid, data_coverage: 0.3 },
  };
  expect(suggestWODEffort(lowCoverageSensor, JSON.stringify(score))).toEqual({
    effort: 8,
    source: "ai",
    rawIntensity: 80,
  });

  // Clamps near-zero intensity to 1 and ignores non-v1 legacy score JSON
  expect(
    suggestWODEffort(undefined, JSON.stringify({ ...score, intensity: 2 })),
  ).toEqual({
    effort: 1,
    source: "ai",
    rawIntensity: 2,
  });
  expect(suggestWODEffort(undefined, '{"intensity":80}')).toBeNull();
});

it("renders non-binding suggested Effort in WODTrainingPanel when effort is null", async () => {
  (historyApi.getWODTraining as jest.Mock).mockResolvedValue({
    ...training,
    effort: null,
    session_load: null,
  });
  (historyApi.updateWODEffort as jest.Mock).mockResolvedValue({
    ...training,
    effort: 8,
    session_load: 160,
  });
  const client = new QueryClient({
    defaultOptions: {
      queries: { retry: false, gcTime: Infinity },
      mutations: { retry: false, gcTime: Infinity },
    },
  });
  let tree: any;
  await act(async () => {
    tree = create(
      createElement(
        QueryClientProvider,
        { client },
        createElement(WODTrainingPanel, {
          sessionId: "new",
          profileId: 1,
          scoreJSON: JSON.stringify(score),
          currentTime: 135,
          isOriginal: true,
          seek: jest.fn(),
        }),
      ),
    );
  });
  await act(async () => {
    await new Promise((resolve) => setTimeout(resolve, 20));
  });

  await click(tree, "추천값 선택");
  await click(tree, "Effort 저장");
  expect(historyApi.updateWODEffort).toHaveBeenCalledWith("new", 8);

  await act(() => tree.unmount());
  client.clear();
});

it("formats observation coverage percentages and unobserved seconds accurately", () => {
  expect(formatObservationCoveragePercent(1)).toBe("100%");
  expect(formatObservationCoveragePercent(0.988)).toBe("98.8%");
  expect(formatObservationCoveragePercent(0.9996)).toBe("99.9%");
  expect(formatObservationCoveragePercent(0.0001)).toBe("0.1%");
  expect(formatObservationCoveragePercent(0)).toBe("0%");
  expect(formatObservationCoveragePercent(null)).toBeNull();
  expect(formatObservationCoveragePercent(undefined)).toBeNull();
  expect(formatObservationCoveragePercent(Number.NaN)).toBeNull();

  expect(formatUnobservedSeconds(1.2)).toBe("1.2");
  expect(formatUnobservedSeconds(12.0)).toBe("12");
  expect(formatUnobservedSeconds(0)).toBeNull();
  expect(formatUnobservedSeconds(-1)).toBeNull();
  expect(formatUnobservedSeconds(null)).toBeNull();
});

it("displays observation confidence in WODTrainingPanel when present", async () => {
  const partialScore = { ...score, observation_coverage: 0.988, observed_seconds: 98.8, unobserved_seconds: 1.2 };
  (historyApi.getWODTraining as jest.Mock).mockResolvedValue({
    ...training,
    score: partialScore,
  });
  const { tree, client } = await mount(JSON.stringify(partialScore));
  const text = JSON.stringify(tree.toJSON());
  expect(text).toContain("관찰 확신도 98.8%");
  await act(() => tree.unmount());
  client.clear();
});
