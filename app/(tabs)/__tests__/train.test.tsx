import { fireEvent, render, waitFor } from "@testing-library/react-native";
import React from "react";
import TrainScreen from "../train";

const mockRouterPush = jest.fn();
const mockFetchAnalysisHistory = jest.fn();
const mockUseLegacyProcessing = jest.fn();
let mockProfileId: number | undefined = undefined;

jest.mock("expo-router", () => ({
  router: { push: (...args: unknown[]) => mockRouterPush(...args) },
}));

jest.mock("react-native-safe-area-context", () => {
  const { View } = jest.requireActual<typeof import("react-native")>(
    "react-native",
  );
  return {
    SafeAreaView: ({ children, ...props }: any) => (
      <View {...props}>{children}</View>
    ),
  };
});

jest.mock("@/components/ui/icon-symbol", () => ({
  IconSymbol: () => null,
}));

jest.mock("@/features/i18n", () => ({
  t: (key: string) => key,
  useLocale: () => "ko",
}));

jest.mock("@/store/useProfileStore", () => ({
  useProfileId: () => mockProfileId,
}));

jest.mock("@/features/wod/history", () => ({
  fetchAnalysisHistory: (...args: unknown[]) => mockFetchAnalysisHistory(...args),
}));
jest.mock("@/features/wod/useLegacyProcessing", () => ({
  useLegacyProcessing: () => mockUseLegacyProcessing(),
}));

jest.mock("@/features/wod/archiveStates", () => ({
  subscribeHistoryChanges: () => () => {},
}));

jest.mock("@/store/useVideoQueue", () => ({
  useVideoQueue: (selector: (s: any) => any) =>
    selector({ items: [{ id: "q1" }, { id: "q2" }] }),
}));

describe("TrainScreen (Phase 2 Light Bento)", () => {
  beforeEach(() => {
    mockProfileId = undefined;
    mockUseLegacyProcessing.mockReturnValue(true);
    jest.clearAllMocks();
  });

  it("keeps recording and local video management when direct upload is paused", () => {
    mockUseLegacyProcessing.mockReturnValue(false);
    const view = render(<TrainScreen />);
    expect(view.queryByTestId("train-upload-card")).toBeNull();
    fireEvent.press(view.getByTestId("train-start-workout-card"));
    expect(mockRouterPush).toHaveBeenCalledWith("/workout/setup");
    fireEvent.press(view.getByTestId("train-queue-card"));
    expect(mockRouterPush).toHaveBeenCalledWith("/queue");
  });

  it("renders Tactical Top Bar, Bento action cards, live queue count badge, and routes cleanly", () => {
    const { getByTestId, getByText } = render(<TrainScreen />);

    expect(getByText("train.eyebrow")).toBeTruthy();
    expect(getByText("train.heroTitle")).toBeTruthy();
    expect(getByText("2")).toBeTruthy();

    fireEvent.press(getByTestId("train-start-workout-card"));
    expect(mockRouterPush).toHaveBeenCalledWith("/workout/setup");

    fireEvent.press(getByTestId("train-upload-card"));
    expect(mockRouterPush).toHaveBeenCalledWith("/upload");

    fireEvent.press(getByTestId("train-queue-card"));
    expect(mockRouterPush).toHaveBeenCalledWith("/queue");
    expect(mockFetchAnalysisHistory).not.toHaveBeenCalled();
  });

  it("renders recent sessions when profile is active and deep-links to confirm tab", async () => {
    mockProfileId = 7;
    mockFetchAnalysisHistory.mockResolvedValueOnce([
      {
        id: 10,
        session_id: "WOD-20261220-RECENT1",
        status: "COMPLETED",
        wod_description: "Fran",
        created_at: "2026-12-20T09:00:00Z",
        input_status: {
          effort_eligible: true,
          effort: null,
          effort_missing: true,
          exercise_interval_count: 3,
          confirmed_interval_count: 0,
          needs_confirmation_count: 0,
          performance_missing: true,
        },
      },
    ]);

    const { getByTestId, getByText } = render(<TrainScreen />);

    await waitFor(() =>
      expect(getByTestId("train-recent-session-WOD-20261220-RECENT1")).toBeTruthy(),
    );
    expect(getByText("train.recentSessions")).toBeTruthy();

    fireEvent.press(getByTestId("train-recent-session-WOD-20261220-RECENT1"));
    expect(mockRouterPush).toHaveBeenCalledWith({
      pathname: "/history/[sessionId]",
      params: { sessionId: "WOD-20261220-RECENT1", tab: "confirm" },
    });
  });
});
