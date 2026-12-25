import React from "react";
import { fireEvent, render } from "@testing-library/react-native";
import { router } from "expo-router";
import { HistoryList, HistorySessionDetail } from "../ui/HistoryList";
import {
  countSectionKinds,
  extractMobileLeadCoaching,
  resolveHistoryTitle,
  selectMobileRepresentativeHighlights,
} from "../historyPresentation";
import type { AnalysisResult } from "../history";

let mockLocale = "ko";
jest.mock("@/features/i18n", () => ({
  t: (key: string, args?: Record<string, unknown>) =>
    args ? `${key}${JSON.stringify(args)}` : key,
  useLocale: () => mockLocale,
}));
jest.mock("@/store/useProfileStore", () => ({ useProfileId: () => 1 }));
jest.mock("@/store/useVideoQueue", () => ({
  useVideoQueue: (selector: (state: any) => any) => selector({ items: [] }),
}));
jest.mock("@/store/useMergeStatus", () => ({
  useHasPendingMerge: () => false,
  useMergeStatus: Object.assign(jest.fn(), {
    getState: () => ({}),
    subscribe: () => () => {},
  }),
}));
jest.mock("../useLegacyProcessing", () => ({ useLegacyProcessing: () => true }));
jest.mock("../api", () => ({
  fetchHighlightResults: jest.fn().mockResolvedValue([]),
  generateHighlight: jest.fn(),
  fetchRelatedWods: jest.fn().mockResolvedValue({ related: [] }),
  archiveHistory: jest.fn(),
  fetchHighlightDownloadURL: jest.fn(),
  fetchVideoDownloadURL: jest.fn(),
  generateHardSub: jest.fn(),
  mergeChunks: jest.fn(),
  retryAnalysis: jest.fn(),
}));
jest.mock("expo-router", () => ({
  router: { push: jest.fn(), setParams: jest.fn() },
}));
jest.mock("expo-router/react-navigation", () => ({ useIsFocused: () => true }));
jest.mock("expo-file-system/legacy", () => ({ deleteAsync: jest.fn() }));
jest.mock("expo-media-library/legacy", () => ({}));
jest.mock("@/features/video/OriginalVideosPending", () => ({
  OriginalVideosPending: () => null,
}));
jest.mock("../ui/WODTrainingCard", () => ({ WODTrainingCard: () => null }));
jest.mock("../ui/WorkoutProgressCard", () => ({
  WorkoutProgressCard: () => null,
}));
jest.mock("../../environment/EnvironmentCard", () => ({
  EnvironmentHistoryCard: () => null,
}));
jest.mock("../ui/ActivitySummaryCard", () => ({
  ActivitySummaryCard: () => null,
}));
jest.mock("../ui/HeartRateSummaryCard", () => ({
  HeartRateSummaryCard: () => null,
}));
jest.mock("../ui/RelatedWodsCard", () => ({ RelatedWodsCard: () => null }));
jest.mock("../ui/StretchRecommendationsCard", () => ({
  StretchRecommendationsCard: () => null,
}));
jest.mock("../ui/WorkoutFatigueCard", () => ({
  WorkoutFatigueCard: () => null,
}));
jest.mock("../ui/HighlightVideoPlayer", () => ({
  HighlightVideoPlayer: () => null,
}));

function makeItem(overrides: Partial<AnalysisResult> = {}): AnalysisResult {
  return {
    id: 1,
    profile_id: 1,
    session_id: "WOD-20261218-01MA3CR89XYZ",
    analysis_type: "wod",
    workout_type: "wod",
    wod_description: "AMRAP 15 · 월볼 15, 로잉 15칼로리\nRest as needed",
    status: "COMPLETED",
    output: "**후반**에 월볼 세트가 더 자주 끊겼어요. 초반 페이스를 유지해보세요.",
    session_score: JSON.stringify({
      evaluation_version: 1,
      overall: 78,
      intensity: 85,
      form: 67,
      consistency: 76,
    }),
    highlight_segments: JSON.stringify([
      {
        start: "0:30",
        end: "0:45",
        startSeconds: 30,
        endSeconds: 45,
        type: "best_form",
        movement: "Row",
      },
      {
        start: "10:13",
        end: "10:25",
        startSeconds: 613,
        endSeconds: 625,
        type: "worst_form",
        movement: "Wallball Shot",
        version: 2,
      },
      {
        start: "11:24",
        end: "11:35",
        startSeconds: 684,
        endSeconds: 695,
        type: "fatigue_point",
        movement: "Wallball Shot",
        version: 2,
      },
    ]),
    available_videos: ["merged"],
    input_status: {
      effort_eligible: true,
      effort: null,
      effort_missing: true,
      exercise_interval_count: 10,
      confirmed_interval_count: 4,
      needs_confirmation_count: 1,
      performance_missing: true,
    },
    created_at: "2026-12-18T11:30:00",
    updated_at: "2026-12-18T11:50:00",
    ...overrides,
  };
}

describe("mobile history presentation helpers", () => {
  it("resolves human-readable titles, extracts lead coaching, prioritizes highlights, and counts kinds", () => {
    const main = makeItem();
    expect(resolveHistoryTitle(main)).toBe("AMRAP 15 · 월볼 15, 로잉 15칼로리");
    expect(
      resolveHistoryTitle(
        makeItem({
          session_id: "WARMUP-20261218-01AAA",
          wod_description: "",
          output: JSON.stringify({ workout_type: "warmup" }),
        }),
      ),
    ).toBe("Warm-up");
    expect(
      resolveHistoryTitle(
        makeItem({
          wod_description: "",
          output: JSON.stringify({ workout_type: "Fran" }),
        }),
      ),
    ).toBe("Fran");

    expect(extractMobileLeadCoaching(main)).toBe(
      "후반에 월볼 세트가 더 자주 끊겼어요.",
    );
    expect(
      extractMobileLeadCoaching(
        makeItem({
          analysis_summary: {
            status: "completed",
            result: { overview: "요약에서 온 코칭 문장입니다. 두 번째 문장." },
          },
        }),
      ),
    ).toBe("요약에서 온 코칭 문장입니다.");
    expect(
      extractMobileLeadCoaching(makeItem({ status: "PENDING" })),
    ).toBeNull();

    const picks = selectMobileRepresentativeHighlights(
      main.highlight_segments,
      2,
    );
    expect(picks.map((p) => p.start)).toEqual(["10:13", "11:24"]);

    const counts = countSectionKinds([
      main,
      makeItem({ id: 2, session_id: "WARMUP-20261218-01BBB", workout_type: "warmup" }),
      makeItem({ id: 3, session_id: "WARMUP-20261218-01CCC", workout_type: "warmup" }),
      makeItem({ id: 4, session_id: "COOLDOWN-20261218-01DDD", workout_type: "cooldown" }),
    ]);
    expect(counts).toEqual({ main: 1, warmup: 2, accessory: 0, cooldown: 1 });
  });
});

describe("HistoryList UX enhancements", () => {
  beforeEach(() => {
    mockLocale = "ko";
    jest.clearAllMocks();
  });

  it("renders title, section counts, input_status chips, score strip, lead coaching, and jumps to scene", () => {
    const main = makeItem();
    const warmup = makeItem({
      id: 2,
      session_id: "WARMUP-20261218-01BBB",
      workout_type: "warmup",
      wod_description: "",
      output: "가동성 준비운동 완료.",
      session_score: undefined,
      highlight_segments: undefined,
      input_status: {
        effort_eligible: false,
        effort: null,
        effort_missing: false,
        exercise_interval_count: 2,
        confirmed_interval_count: 2,
        needs_confirmation_count: 0,
        performance_missing: false,
      },
      created_at: "2026-12-18T11:00:00",
    });

    const view = render(<HistoryList data={[main, warmup]} loading={false} />);

    expect(view.getByText("AMRAP 15 · 월볼 15, 로잉 15칼로리")).toBeTruthy();
    expect(
      view.getByText(
        'history.sectionSummaryMain{"count":1} · history.sectionSummaryWarmup{"count":1}',
      ),
    ).toBeTruthy();
    expect(
      view.getByText(
        'historyList.performanceNeedsRecheck{"confirmed":4,"total":10}',
      ),
    ).toBeTruthy();
    expect(view.getByText("historyList.effortMissing")).toBeTruthy();
    expect(
      view.getByText(
        'historyList.performanceConfirmed{"confirmed":2,"total":2}',
      ),
    ).toBeTruthy();
    expect(view.getByText("historyList.aiEvaluationBadge")).toBeTruthy();
    expect(view.getByText("78")).toBeTruthy();
    expect(
      view.getByText("후반에 월볼 세트가 더 자주 끊겼어요."),
    ).toBeTruthy();

    fireEvent.press(
      view.getByText(/historyList\.jumpToScene\{"time":"10:13"\}/),
    );
    expect(router.push).toHaveBeenCalledWith({
      pathname: "/workout/player",
      params: {
        sessionId: main.session_id,
        profileId: "1",
        videoKind: "merged",
        startSecs: "613",
        endSecs: "625",
      },
    });
  });

  it("renders filtered empty state and clears filter", () => {
    const onClear = jest.fn();
    const view = render(
      <HistoryList
        data={[]}
        loading={false}
        missingFilter="performance"
        onClearMissingFilter={onClear}
      />,
    );

    expect(view.getByText("history.noMatchingHistory")).toBeTruthy();
    fireEvent.press(view.getByText("history.clearFilter"));
    expect(onClear).toHaveBeenCalledTimes(1);
  });

  it("shows Original: KO badge only in EN locale when AI text contains Korean", () => {
    const main = makeItem();
    const koView = render(<HistoryList data={[main]} loading={false} />);
    expect(koView.queryByTestId(`content-lang-badge-${main.session_id}`)).toBeNull();

    mockLocale = "en";
    const enView = render(<HistoryList data={[main]} loading={false} />);
    expect(enView.getByTestId(`content-lang-badge-${main.session_id}`)).toBeTruthy();
    expect(enView.getByText("historyList.generatedInKorean")).toBeTruthy();
  });

  it("renders compact history rows and routes to dedicated session detail and confirm tab", () => {
    const main = makeItem();
    const view = render(
      <HistoryList data={[main]} loading={false} variant="compact" />,
    );

    expect(view.getByTestId(`compact-history-row-${main.session_id}`)).toBeTruthy();
    expect(view.getByText("78")).toBeTruthy();
    fireEvent.press(view.getByText("historyList.confirmIntervalsCta"));
    expect(router.push).toHaveBeenCalledWith({
      pathname: "/history/[sessionId]",
      params: { sessionId: main.session_id, tab: "confirm" },
    });

    fireEvent.press(view.getByTestId(`compact-history-row-${main.session_id}`));
    expect(router.push).toHaveBeenCalledWith({
      pathname: "/history/[sessionId]",
      params: { sessionId: main.session_id },
    });
  });

  it("renders HistorySessionDetail with hero score bars and tab switching", () => {
    const main = makeItem();
    const view = render(<HistorySessionDetail item={main} initialTab="summary" />);

    expect(view.getByTestId(`session-detail-${main.session_id}`)).toBeTruthy();
    expect(view.getByText("78")).toBeTruthy();
    expect(view.getByText("history.coachNotesTitle")).toBeTruthy();

    fireEvent.press(view.getByTestId("detail-tab-confirm"));
    expect(
      view.getByTestId("detail-tab-confirm").props.accessibilityState.selected,
    ).toBe(true);

    fireEvent.press(view.getByTestId("detail-tab-metrics"));
    expect(view.getByText(main.session_id)).toBeTruthy();
  });
});
