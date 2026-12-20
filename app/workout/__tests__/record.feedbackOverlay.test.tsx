import React from "react";
import { act, fireEvent, render, waitFor, within } from "@testing-library/react-native";
import WorkoutRecordPage from "../record";
import { AppState, StyleSheet } from "react-native";
import { SafeAreaInsetsContext } from "react-native-safe-area-context";
import { OrientationLock } from "expo-screen-orientation";
import type { ActivitySummary } from "../../../shared/activity";
import type { LiveFeedbackItem } from "../../../features/wod/liveFeedback";

jest.mock("@/features/wod/recentWorkoutSetup", () => ({ saveRecordingSetup: jest.fn(async () => {}), validateRecordingSetup: jest.fn(async () => {}) }));
const mockStartCamera = jest.fn();
const mockCameraMount = jest.fn();
const mockCameraUnmount = jest.fn();
const mockStopCamera = jest.fn();
const mockOrientationLock = jest.fn().mockResolvedValue(undefined);
const mockNavGoBack = jest.fn();
const mockRouterBack = jest.fn();
const mockRouterReplace = jest.fn();
const mockRequestCameraPermission = jest.fn();
const mockRequestMicPermission = jest.fn();
const mockPoseEnabled = jest.fn();
const mockFrameProcessor = { type: "readonly", frameProcessor: jest.fn() };
const mockNative = {
  startRecording: (...args: unknown[]) => mockStartCamera(...args),
  stopRecording: () => mockStopCamera(),
  takeSnapshot: jest.fn(),
};

function feedback(id: number, text = `cue ${id}`): LiveFeedbackItem {
  return { id, startSecs: (id - 1) * 10, endSecs: id * 10, text, exerciseType: "Power Clean" };
}

let mockLiveFeedback: {
  sessionId?: string;
  feedbackItems: LiveFeedbackItem[];
  captureAdvice?: string;
  summary?: ActivitySummary;
};

let mockRouteParams: Record<string, string> = {};
let mockMonitorData = { confidence: 0, motion: 0, isWorkingOut: false };
let mockPoseStatus: "loading" | "loaded" | "error" = "loading";
let mockHasInference = false;
let mockPoseError: string | null = null;
let mockNavCanGoBack = false;
let mockCanGoBack = true;
let mockCameraPermission = true;
let mockMicPermission = true;
let mockCameraAvailable = true;
let mockFocused = true;

jest.mock("expo-router", () => ({
  router: {
    replace: (...args: unknown[]) => mockRouterReplace(...args),
    back: () => mockRouterBack(),
    canGoBack: () => mockCanGoBack,
    push: jest.fn(),
  },
  useNavigation: () => ({
    canGoBack: () => mockNavCanGoBack,
    goBack: () => mockNavGoBack(),
  }),
  useFocusEffect: (effect: () => void | (() => void)) => {
    const ReactActual = jest.requireActual<typeof import("react")>("react");
    ReactActual.useEffect(effect, [effect]);
  },
  useLocalSearchParams: () => ({
    autoRecord: "true",
    continuousRecording: "true",
    showSkeleton: "false",
    skipCompression: "true",
    ...mockRouteParams,
  }),
}));

jest.mock("expo-router/react-navigation", () => ({ useIsFocused: () => mockFocused }));

jest.mock("react-native-vision-camera", () => {
  const ReactActual = jest.requireActual<typeof import("react")>("react");
  const { View } = jest.requireActual<typeof import("react-native")>("react-native");
  return {
    Camera: ReactActual.forwardRef((_props: any, ref: any) => {
      ReactActual.useImperativeHandle(ref, () => mockNative, []);
      ReactActual.useEffect(() => {
        mockCameraMount();
        _props.onInitialized();
        return () => mockCameraUnmount();
      }, []);
      return ReactActual.createElement(View, _props);
    }),
    useCameraDevice: (position: string) => mockCameraAvailable ? { id: position, physicalDevices: [] } : undefined,
    useCameraFormat: () => ({ videoWidth: 1280, videoHeight: 720, videoStabilizationModes: [] }),
    useCameraPermission: () => ({ hasPermission: mockCameraPermission, requestPermission: mockRequestCameraPermission }),
    useMicrophonePermission: () => ({ hasPermission: mockMicPermission, requestPermission: mockRequestMicPermission }),
  };
});

jest.mock("@/components/ui/icon-symbol", () => {
  const ReactActual = jest.requireActual<typeof import("react")>("react");
  const { Text } = jest.requireActual<typeof import("react-native")>("react-native");
  return { IconSymbol: ({ name }: { name: string }) => ReactActual.createElement(Text, {}, name) };
});

jest.mock("@/features/i18n", () => ({
  t: (key: string, options?: { value?: string; count?: number }) => {
    const value = options?.value ?? options?.count;
    return value === undefined ? key : `${key}:${value}`;
  },
  useLocale: () => "ko",
}));

jest.mock("@/features/auth/useAuthStore", () => ({
  useAuthStore: {
    getState: () => ({
      userId: 7,
      isLoggedIn: true,
      sessionExpiredDuringRecording: false,
      setRecordingActive: jest.fn(),
      finishDeferredUnauthorized: jest.fn(),
    }),
  },
}));

jest.mock("@/store/useProfileStore", () => ({
  useProfileStore: (selector: (value: unknown) => unknown) => selector({ activeProfileId: 3 }),
}));

jest.mock("@/store/useMergeStatus", () => ({
  useMergeStatus: { getState: () => ({ addPending: jest.fn(), removePending: jest.fn() }) },
}));

jest.mock("@/features/wod/workoutType", () => ({
  buildWorkoutSessionId: () => "WOD-20260929-TEST",
  parseWorkoutType: () => "WOD",
  formatWorkoutTypeLabel: () => "WOD",
}));

const mockRef = { ownerUserId: 7, profileId: 3, sessionId: "WOD-20260929-TEST" };

jest.mock("@/features/video/originalVideoStore", () => ({
  prepareOriginalSession: jest.fn(async () => mockRef),
  beginOriginalChunk: jest.fn().mockImplementation(async (_ref: unknown, order: number) => `file:///documents/run-${order}/`),
  addOriginalChunk: jest.fn().mockResolvedValue({}),
  markOriginalRecordingStopped: jest.fn().mockResolvedValue({}),
  finalizeAndSaveOriginal: jest.fn().mockResolvedValue({ status: "saved" }),
  holdOriginalFiles: () => () => {},
}));

jest.mock("@/modules/apple-on-device-ai", () => ({ environmentNativeAvailable: false, appleEnvironment: {} }));
jest.mock("@/features/environment/store", () => ({ flushEnvironmentUploads: async () => {} }));
jest.mock("@/features/environment/useEnvironmentRecorder", () => ({
  useEnvironmentRecorder: () => ({
    status: "off",
    start: jest.fn(),
    stop: jest.fn().mockResolvedValue(undefined),
    pause: jest.fn(),
    resume: jest.fn(),
    event: jest.fn(),
    offerChunk: jest.fn(),
  }),
}));
jest.mock("@/features/environment/EnvironmentCard", () => ({ EnvironmentLiveCard: () => null }));
jest.mock("@/features/wod/useLiveWorkoutFeedback", () => ({
  useLiveWorkoutFeedback: () => mockLiveFeedback,
}));
jest.mock("@/features/wod/ui/ActivitySummaryCard", () => ({ ActivitySummaryContent: () => null }));
jest.mock("@/features/ai-coach/ui/AppleAiFeedbackCard", () => ({ AppleAiFeedbackCard: () => null }));
jest.mock("@/features/ai-coach/useAppleAiFeedback", () => ({
  useAppleAiFeedback: () => ({ status: "off", stop: jest.fn().mockResolvedValue(undefined) }),
}));
jest.mock("@/features/ai-coach/appleAiUpload", () => ({ saveAppleAiObservation: async () => {}, flushAppleAiUploads: async () => {} }));
jest.mock("@/features/debug/telemetryRecorder", () => ({ TelemetryRecorder: { start: () => {}, registerProvider: () => {}, stop: async () => null } }));
jest.mock("@/features/debug/telemetryUpload", () => ({ enqueueUpload: async () => {}, flushPendingUploads: async () => {} }));
jest.mock("@/features/wod/api", () => ({
  createSession: jest.fn(async (opts: any) => ({
    session_id: opts?.sessionId || "WOD-20260929-TEST",
    status: "started",
    workout_type: opts?.workoutType || "wod",
  })),
  mergeChunks: async () => {},
  processWorkoutChunk: jest.fn(),
  is4xxError: (err: any) => Boolean(err?.status >= 400 && err?.status < 500),
  getErrorStatusCode: (err: any) => err?.status ?? null,
}));
jest.mock("expo-keep-awake", () => ({ activateKeepAwakeAsync: async () => {}, deactivateKeepAwake: () => {} }));
jest.mock("expo-media-library/legacy", () => ({ requestPermissionsAsync: async () => ({ granted: true }) }));
jest.mock("expo-screen-orientation", () => ({
  lockAsync: (...args: unknown[]) => mockOrientationLock(...args),
  OrientationLock: { DEFAULT: 0, LANDSCAPE: 5, PORTRAIT_UP: 3 },
}));
jest.mock("react-native-compressor", () => ({ Video: { compress: async (path: string) => path } }));
jest.mock("@/features/health/polar/polarSensorRecorder", () => ({
  PolarSensorRecorder: {
    start: () => {},
    pause: () => {},
    resume: () => {},
    stop: async () => null,
    getLiveStatus: () => ({ accSamples: 0, dropped: null }),
  },
}));
jest.mock("@/features/health/polar/sensorTelemetryUpload", () => ({ enqueueSensorUpload: async () => {}, flushSensorUploads: async () => {} }));
let mockBatteryLevel: number | null = 85;
jest.mock("@/features/health/useBleHeartRate", () => ({
  useBleHeartRate: () => ({
    bpm: 0,
    quality: "missing",
    status: "off",
    batteryLevel: mockBatteryLevel,
    getReading: () => ({ bpm: null }),
    resetQuality: () => {},
  }),
}));
jest.mock("@/features/ai-coach/frame-processors/usePoseDetection", () => ({
  usePoseDetection: (enabled: boolean) => {
    mockPoseEnabled(enabled);
    return {
      frameProcessor: enabled ? mockFrameProcessor : undefined,
      poseResult: { value: [] },
      isModelLoaded: enabled && mockPoseStatus === "loaded",
      status: enabled ? mockPoseStatus : "disabled",
      hasInference: enabled && mockHasInference,
      error: enabled ? mockPoseError : null,
      monitorData: mockMonitorData,
    };
  },
}));
jest.mock("@/features/ai-coach/ui/EnergyMonitor", () => ({ EnergyMonitor: () => null }));
jest.mock("@/features/ai-coach/ui/SkeletonOverlay", () => {
  const ReactActual = jest.requireActual<typeof import("react")>("react");
  const { View } = jest.requireActual<typeof import("react-native")>("react-native");
  return { SkeletonOverlay: () => ReactActual.createElement(View, { testID: "mock-skeleton" }) };
});

function summary(movements: ActivitySummary["movements"], available = true): ActivitySummary {
  return {
    version: 1, available, source_version: "v1", review_version: 1,
    review_state: "provisional", coverage_scope: "recorded_chunks",
    movements, unassessed: [], reviews: [],
  };
}

describe("WorkoutRecordPage Feedback Overlay UI", () => {
  beforeEach(() => {
    mockStartCamera.mockClear();
    mockCameraMount.mockClear();
    mockCameraUnmount.mockClear();
    mockStopCamera.mockClear();
    mockNavGoBack.mockClear();
    mockRouterBack.mockClear();
    mockRouterReplace.mockClear();
    mockPoseEnabled.mockClear();
    mockRequestCameraPermission.mockReset().mockResolvedValue(false);
    mockRequestMicPermission.mockReset().mockResolvedValue(false);
    mockOrientationLock.mockReset().mockResolvedValue(undefined);
    mockRouteParams = {};
    mockLiveFeedback = { feedbackItems: [feedback(1, "팔꿈치를 높게 유지하세요.")] };
    mockMonitorData = { confidence: 0, motion: 0, isWorkingOut: false };
    mockPoseStatus = "loading";
    mockHasInference = false;
    mockPoseError = null;
    mockNavCanGoBack = false;
    mockCanGoBack = true;
    mockCameraPermission = true;
    mockMicPermission = true;
    mockCameraAvailable = true;
    mockFocused = true;
    AppState.currentState = "active";
  });
  afterEach(() => jest.restoreAllMocks());

  it("keeps telemetry hidden by default and expands upon user toggle", async () => {
    const view = render(<WorkoutRecordPage />);
    await waitFor(() => expect(view.getByLabelText("overlay.recording.stop")).toBeTruthy());

    // Stop button is always present
    expect(view.getByText("square.fill")).toBeTruthy();

    // By default, telemetry section is collapsed/hidden
    expect(view.queryByText("overlay.feedback.title")).toBeNull();
    expect(view.queryByText("poseDebug.title")).toBeNull();
    expect(view.queryByText("overlay.recording.observedActivityTitle")).toBeNull();

    // Toggle button to expand telemetry is present
    expect(view.getByLabelText("overlay.recording.expandTelemetry")).toBeTruthy();

    // Expand telemetry via toggle
    fireEvent.press(view.getByLabelText("overlay.recording.expandTelemetry"));

    // Now telemetry is visible
    await waitFor(() => {
      expect(view.getByText("overlay.feedback.title")).toBeTruthy();
    });
    expect(view.getByText("팔꿈치를 높게 유지하세요.")).toBeTruthy();
    expect(view.getByText("overlay.feedback.collapse")).toBeTruthy();
    expect(view.queryByText("poseDebug.title")).toBeNull();
    expect(view.getByText("overlay.recording.observedActivityTitle")).toBeTruthy();

    // Inside feedback card, collapsing feedback text works
    fireEvent.press(view.getByLabelText("overlay.feedback.collapse"));
    await waitFor(() => {
      expect(view.getByText("overlay.feedback.expand")).toBeTruthy();
    });
    expect(view.queryByText("overlay.feedback.title")).toBeNull();

    // Collapsing entire telemetry via main toggle button
    fireEvent.press(view.getByLabelText("overlay.recording.collapseTelemetry"));

    // Telemetry is collapsed again
    await waitFor(() => {
      expect(view.queryByText("poseDebug.title")).toBeNull();
    });
    expect(view.queryByText("overlay.feedback.title")).toBeNull();

    // Press stop recording
    fireEvent.press(view.getByText("square.fill"));
    view.unmount();
  });

  it("shows three recent capture ranges, keeps older rows still, and returns to the latest feedback", async () => {
    const items = [7, 6, 5, 4, 3].map(id => feedback(id));
    mockLiveFeedback = { feedbackItems: items, captureAdvice: "발끝까지 보이게 해주세요." };
    const view = render(<WorkoutRecordPage />);
    await waitFor(() => expect(view.getByLabelText("overlay.recording.stop")).toBeTruthy());
    fireEvent.press(view.getByLabelText("overlay.recording.expandTelemetry"));

    expect(view.getByText("overlay.feedback.captureTime")).toBeTruthy();
    expect(view.getByText("01:00–01:10")).toBeTruthy();
    expect(view.getAllByText("Power Clean")).toHaveLength(3);
    expect(view.getByText("cue 5")).toBeTruthy();
    expect(view.queryByText("cue 4")).toBeNull();
    expect(view.getByText(/발끝까지/)).toBeTruthy();
    fireEvent.press(view.getByText("overlay.feedback.showOlder:2"));
    expect(view.getByText("cue 3")).toBeTruthy();

    mockLiveFeedback = { feedbackItems: [feedback(8), feedback(7, "updated"), ...items.slice(1)] };
    view.rerender(<WorkoutRecordPage />);
    expect(view.queryByText(/발끝까지/)).toBeNull();
    expect(view.queryByText("cue 8")).toBeNull();
    expect(view.getByText("cue 7")).toBeTruthy();
    expect(view.getByText("cue 3")).toBeTruthy();
    fireEvent.press(view.getByText("overlay.feedback.showNew:1"));
    expect(view.getByText("cue 8")).toBeTruthy();
    expect(view.getByText("updated")).toBeTruthy();
    expect(view.queryByText("cue 3")).toBeNull();
    expect(mockCameraMount).toHaveBeenCalledTimes(1);
    expect(mockCameraUnmount).not.toHaveBeenCalled();
    view.unmount();
  });

  it("keeps the feedback card closed as results arrive, including while telemetry is hidden", async () => {
    const view = render(<WorkoutRecordPage />);
    await waitFor(() => expect(view.getByLabelText("overlay.recording.stop")).toBeTruthy());
    fireEvent.press(view.getByLabelText("overlay.recording.expandTelemetry"));
    fireEvent.press(view.getByLabelText("overlay.feedback.collapse"));
    fireEvent.press(view.getByLabelText("overlay.recording.collapseTelemetry"));
    mockLiveFeedback = { feedbackItems: [feedback(2), feedback(1)] };
    view.rerender(<WorkoutRecordPage />);
    fireEvent.press(view.getByLabelText("overlay.recording.expandTelemetry"));
    expect(view.queryByText("overlay.feedback.title")).toBeNull();
    expect(view.queryByText("cue 1")).toBeNull();
    fireEvent.press(view.getByLabelText("overlay.feedback.expand"));
    expect(view.getByText("cue 2")).toBeTruthy();
    expect(view.getByText("cue 1")).toBeTruthy();
    view.unmount();
  });

  it("reveals older cues in batches and drops the open history when the session changes", async () => {
    mockLiveFeedback = {
      sessionId: "first",
      feedbackItems: Array.from({ length: 15 }, (_, index) => feedback(15 - index)),
    };
    const view = render(<WorkoutRecordPage />);
    await waitFor(() => expect(view.getByLabelText("overlay.recording.stop")).toBeTruthy());
    fireEvent.press(view.getByLabelText("overlay.recording.expandTelemetry"));
    expect(view.getByText("overlay.feedback.total:15")).toBeTruthy();
    fireEvent.press(view.getByText("overlay.feedback.showOlder:10"));
    expect(view.getAllByText("Power Clean")).toHaveLength(13);
    expect(view.queryByText("cue 1")).toBeNull();
    fireEvent.press(view.getByText("overlay.feedback.showOlder:2"));
    expect(view.getByText("cue 1")).toBeTruthy();
    expect(view.getByText("overlay.feedback.showLatest")).toBeTruthy();

    mockLiveFeedback = { sessionId: "second", feedbackItems: [] };
    view.rerender(<WorkoutRecordPage />);
    expect(view.getByText("overlay.feedback.empty")).toBeTruthy();
    expect(view.queryByText(/cue \d+/)).toBeNull();
    expect(view.queryByText("overlay.feedback.showLatest")).toBeNull();
    view.unmount();
  });

  it("renders slim status bar, controls without lap/flag icon, and handles flip camera", async () => {
    const view = render(<WorkoutRecordPage />);
    await waitFor(() => expect(view.getByLabelText("overlay.recording.stop")).toBeTruthy());

    // Slim status bar elements: REC and Polar H10 battery
    expect(view.getByText("overlay.recording.rec")).toBeTruthy();
    expect(view.getByText("85%")).toBeTruthy();

    // Control bar: Lap (flag/report) icon MUST NOT exist
    expect(view.queryByLabelText("overlay.recording.lap")).toBeNull();

    // Core controls are present
    expect(view.getByLabelText("overlay.recording.pause")).toBeTruthy();
    expect(view.getByLabelText("overlay.recording.stop")).toBeTruthy();
    expect(view.getByLabelText("overlay.recording.flipCamera")).toBeTruthy();

    // Pressing Flip Camera works without error
    fireEvent.press(view.getByLabelText("overlay.recording.flipCamera"));

    // Stop button works
    fireEvent.press(view.getByText("square.fill"));
    view.unmount();
  });

  it.each([undefined, summary([]), summary([{ movement: "Plank", unit: "seconds", count: 0, seconds: 30 }], false)])(
    "shows no observations instead of substituting planned movements (%#)", async (value) => {
      mockRouteParams = { movements: "Back Squat, Front Squat" };
      mockLiveFeedback = { feedbackItems: [], summary: value };
      const view = render(<WorkoutRecordPage />);
      await waitFor(() => expect(view.getByLabelText("overlay.recording.stop")).toBeTruthy());
      fireEvent.press(view.getByLabelText("overlay.recording.expandTelemetry"));
      expect(view.getByText("activity.noEvidence")).toBeTruthy();
      for (const text of ["Back Squat", "Front Squat", "Plank", "15", "4", "overlay.recording.sensorSynced"]) {
        expect(view.queryByText(text)).toBeNull();
      }
      view.unmount();
    },
  );

  it("does not invent default squats when no movements were configured", async () => {
    mockLiveFeedback = { feedbackItems: [] };
    const view = render(<WorkoutRecordPage />);
    await waitFor(() => expect(view.getByLabelText("overlay.recording.stop")).toBeTruthy());
    fireEvent.press(view.getByLabelText("overlay.recording.expandTelemetry"));
    expect(view.getByText("activity.noEvidence")).toBeTruthy();
    expect(view.queryByText("Back Squat")).toBeNull();
    expect(view.queryByText("Front Squat")).toBeNull();
    view.unmount();
  });

  it("preserves repetitions, seconds, and provisional status in mixed observations", async () => {
    mockLiveFeedback = { feedbackItems: [], summary: summary([
      { movement: "Squat", unit: "reps", count: 7, seconds: 0 },
      { movement: "Plank", unit: "seconds", count: 0, seconds: 30.25 },
    ]) };
    const view = render(<WorkoutRecordPage />);
    await waitFor(() => expect(view.getByLabelText("overlay.recording.stop")).toBeTruthy());
    fireEvent.press(view.getByLabelText("overlay.recording.expandTelemetry"));
    const squat = within(view.getByTestId("observed-movement-Squat-reps"));
    const plank = within(view.getByTestId("observed-movement-Plank-seconds"));
    expect(squat.getByText("7")).toBeTruthy();
    expect(squat.getByText("overlay.recording.repsUnit")).toBeTruthy();
    expect(plank.getByText("30.3")).toBeTruthy();
    expect(plank.getByText("overlay.recording.secondsUnit")).toBeTruthy();
    expect(plank.queryByText("0")).toBeNull();
    expect(view.getByText("activity.state.provisional")).toBeTruthy();
    view.unmount();
  });

  it.each([true, false])("renders only measured pose diagnostics (moving=%s)", async (moving) => {
    mockRouteParams = { previewOnly: "true", autoRecord: "false" };
    mockPoseStatus = "loaded";
    mockHasInference = true;
    mockMonitorData = { confidence: 0.8, motion: 0.025, isWorkingOut: moving };
    const view = render(<WorkoutRecordPage />);
    expect(view.getByText("poseDebug.title")).toBeTruthy();
    expect(view.getByText("poseDebug.status.loaded")).toBeTruthy();
    expect(view.getByText("overlay.recording.detectionConfidence:80")).toBeTruthy();
    expect(view.getByText("overlay.recording.motionMagnitude:0.025")).toBeTruthy();
    expect(view.getByText(`overlay.recording.${moving ? "motionDetected" : "motionNotDetected"}`)).toBeTruthy();
    expect(view.queryByText(/eccentric_descent|ankle_symmetry|stability_index|motion_velocity|ms/)).toBeNull();
    view.unmount();
  });

  it("shows model loading without fabricated pose measurements", async () => {
    mockRouteParams = { previewOnly: "true", autoRecord: "false" };
    const view = render(<WorkoutRecordPage />);
    expect(view.getByText("poseDebug.status.loading")).toBeTruthy();
    expect(view.getByText("poseDebug.noInference")).toBeTruthy();
    expect(view.queryByText(/overlay.recording.detectionConfidence|overlay.recording.motionMagnitude/)).toBeNull();
    view.unmount();
  });

  it.each([
    { status: "loaded" as const, expected: "waiting", error: null },
    { status: "error" as const, expected: "error", error: "Native inference failed" },
  ])("distinguishes preview $expected from measured zero", ({ status, expected, error }) => {
    mockRouteParams = { previewOnly: "true", autoRecord: "false" };
    mockPoseStatus = status;
    mockPoseError = error;
    const view = render(<WorkoutRecordPage />);
    expect(view.getByText(`poseDebug.status.${expected}`)).toBeTruthy();
    expect(view.getByText("poseDebug.noInference")).toBeTruthy();
    expect(view.queryByText(/overlay.recording.detectionConfidence|overlay.recording.motionMagnitude/)).toBeNull();
    view.unmount();
  });

  it("shows a measured zero after inference instead of the waiting message", () => {
    mockRouteParams = { previewOnly: "true", autoRecord: "false" };
    mockPoseStatus = "loaded";
    mockHasInference = true;
    const view = render(<WorkoutRecordPage />);
    expect(view.getByText("poseDebug.status.loaded")).toBeTruthy();
    expect(view.getByText("overlay.recording.detectionConfidence:0")).toBeTruthy();
    expect(view.getByText("overlay.recording.motionMagnitude:0.000")).toBeTruthy();
    expect(view.queryByText("poseDebug.noInference")).toBeNull();
    view.unmount();
  });

  it.each(["true", "false"])("keeps MoveNet disabled on the recording route (autoRecord=%s)", async (autoRecord) => {
    mockRouteParams = { autoRecord, showSkeleton: "true" };
    const view = render(<WorkoutRecordPage />);
    await waitFor(() => expect(view.getByLabelText(autoRecord === "true" ? "overlay.recording.stop" : "Start Recording")).toBeTruthy());
    expect(mockPoseEnabled.mock.calls.length).toBeGreaterThan(0);
    expect(mockPoseEnabled.mock.calls.every(([enabled]) => enabled === false)).toBe(true);
    expect(view.getByTestId("recording-camera").props.frameProcessor).toBeUndefined();
    expect(view.queryByTestId("preview-skeleton-overlay")).toBeNull();
    fireEvent.press(view.getByLabelText("overlay.recording.expandTelemetry"));
    expect(view.queryByText("poseDebug.title")).toBeNull();
    view.unmount();
  });

  it("previews without microphone permission or accidental auto-recording and supports flip and skeleton controls", () => {
    mockRouteParams = { previewOnly: "true", autoRecord: "true", showSkeleton: "false" };
    mockMicPermission = false;
    mockPoseStatus = "loaded";
    mockHasInference = true;
    const view = render(<WorkoutRecordPage />);
    expect(mockPoseEnabled).toHaveBeenLastCalledWith(true);
    expect(view.getByTestId("recording-camera").props.audio).toBe(false);
    expect(view.getByTestId("recording-camera").props.frameProcessor).toBe(mockFrameProcessor);
    expect(mockRequestMicPermission).not.toHaveBeenCalled();
    expect(mockStartCamera).not.toHaveBeenCalled();
    expect(view.queryByLabelText("Start Recording")).toBeNull();
    expect(view.queryByLabelText("overlay.recording.stop")).toBeNull();
    expect(view.getByText("poseDebug.title")).toBeTruthy();
    expect(view.getByTestId("recording-camera").props.device.id).toBe("back");
    fireEvent.press(view.getByLabelText("overlay.recording.flipCamera"));
    expect(view.getByTestId("recording-camera").props.device.id).toBe("front");
    const toggle = view.getByTestId("preview-skeleton-toggle");
    expect(toggle.props.accessibilityLabel).toBe("setup.skeletonOverlay");
    expect(toggle.props.value).toBe(false);
    expect(view.queryByTestId("preview-skeleton-overlay")).toBeNull();
    fireEvent(toggle, "valueChange", true);
    expect(view.getByTestId("preview-skeleton-toggle").props.value).toBe(true);
    expect(view.getByTestId("preview-skeleton-overlay")).toBeTruthy();
    expect(mockStartCamera).not.toHaveBeenCalled();
    view.unmount();
  });

  it.each(["permission", "device"])("keeps a back action available when preview has no camera %s", (missing) => {
    mockRouteParams = { previewOnly: "true", autoRecord: "true" };
    mockCameraPermission = missing !== "permission";
    mockCameraAvailable = missing !== "device";
    const view = render(<WorkoutRecordPage />);
    expect(view.getByText(`overlay.recording.${missing === "permission" ? "cameraPermissionRequired" : "noCamera"}`)).toBeTruthy();
    expect(view.queryByTestId("recording-camera")).toBeNull();
    expect(mockPoseEnabled.mock.calls.every(([enabled]) => enabled === false)).toBe(true);
    fireEvent.press(view.getByLabelText("common.back"));
    expect(mockRouterBack).toHaveBeenCalledTimes(1);
    expect(mockRequestMicPermission).not.toHaveBeenCalled();
    expect(mockStartCamera).not.toHaveBeenCalled();
    view.unmount();
  });

  it.each([true, false])("stops preview inference before leaving (navigation history=%s)", (canGoBack) => {
    mockRouteParams = { previewOnly: "true", autoRecord: "false" };
    mockCanGoBack = canGoBack;
    const view = render(<WorkoutRecordPage />);
    expect(mockPoseEnabled).toHaveBeenLastCalledWith(true);
    fireEvent.press(view.getByLabelText("common.back"));
    expect(mockPoseEnabled).toHaveBeenLastCalledWith(false);
    expect(view.getByTestId("recording-camera").props.isActive).toBe(false);
    if (canGoBack) expect(mockRouterBack).toHaveBeenCalledTimes(1);
    else expect(mockRouterReplace).toHaveBeenCalledWith("/workout/setup");
    expect(mockStartCamera).not.toHaveBeenCalled();
    view.unmount();
  });

  it("dispatches screen-scoped navigation.goBack() in preview mode when stack history exists", () => {
    mockRouteParams = { previewOnly: "true", autoRecord: "false" };
    mockNavCanGoBack = true;
    const view = render(<WorkoutRecordPage />);
    expect(mockPoseEnabled).toHaveBeenLastCalledWith(true);

    fireEvent.press(view.getByTestId("vision-back-button"));

    expect(mockPoseEnabled).toHaveBeenLastCalledWith(false);
    expect(view.getByTestId("recording-camera").props.isActive).toBe(false);
    expect(mockNavGoBack).toHaveBeenCalledTimes(1);
    expect(mockRouterBack).not.toHaveBeenCalled();
    expect(mockRouterReplace).not.toHaveBeenCalled();
    expect(mockStartCamera).not.toHaveBeenCalled();
    view.unmount();
  });

  it("preserves parent safe-area insets inside fullScreenModal preview so the back button clears the status bar", () => {
    mockRouteParams = { previewOnly: "true", autoRecord: "false" };
    mockNavCanGoBack = true;
    const view = render(
      <SafeAreaInsetsContext.Provider value={{ top: 59, bottom: 34, left: 0, right: 0 }}>
        <WorkoutRecordPage />
      </SafeAreaInsetsContext.Provider>,
    );

    const rootStyle = StyleSheet.flatten(view.getByTestId("vision-recording-root").props.style);
    expect(rootStyle.paddingTop).toBe(67);
    expect(rootStyle.paddingBottom).toBe(42);

    fireEvent.press(view.getByTestId("vision-back-button"));
    expect(mockNavGoBack).toHaveBeenCalledTimes(1);
    view.unmount();
  });

  it("runs preview inference only while focused and active", () => {
    mockRouteParams = { previewOnly: "true", autoRecord: "false" };
    let onAppStateChange: ((state: import("react-native").AppStateStatus) => void) | undefined;
    jest.spyOn(AppState, "addEventListener").mockImplementation((_type, listener) => {
      onAppStateChange = listener;
      return { remove: jest.fn() };
    });
    const view = render(<WorkoutRecordPage />);
    expect(mockPoseEnabled).toHaveBeenLastCalledWith(true);
    mockFocused = false;
    view.rerender(<WorkoutRecordPage />);
    expect(mockPoseEnabled).toHaveBeenLastCalledWith(false);
    mockFocused = true;
    view.rerender(<WorkoutRecordPage />);
    expect(mockPoseEnabled).toHaveBeenLastCalledWith(true);
    act(() => onAppStateChange?.("inactive"));
    expect(mockPoseEnabled).toHaveBeenLastCalledWith(false);
    act(() => onAppStateChange?.("active"));
    expect(mockPoseEnabled).toHaveBeenLastCalledWith(true);
    expect(mockStartCamera).not.toHaveBeenCalled();
    view.unmount();
  });

  it.each([
    { width: 844, height: 390, remainingHeight: 307, aspectRatio: "16:9", ratio: 16 / 9 },
    { width: 568, height: 320, remainingHeight: 245, aspectRatio: "4:3", ratio: 4 / 3 },
    { width: 390, height: 844, remainingHeight: 560, aspectRatio: "16:9", ratio: 9 / 16 },
    { width: 390, height: 844, remainingHeight: 560, aspectRatio: "4:3", ratio: 3 / 4 },
  ])("fits the measured camera area at $width x $height ($aspectRatio)", async ({ width, height, remainingHeight, aspectRatio, ratio }) => {
    const rn = require("react-native");
    jest.spyOn(rn, "useWindowDimensions").mockReturnValue({ width, height, scale: 3, fontScale: 1 });
    mockRouteParams = { aspectRatio };
    const view = render(<WorkoutRecordPage />);
    await waitFor(() => expect(view.getByLabelText("overlay.recording.stop")).toBeTruthy());
    const availableWidth = width - 64; // Remaining area after safe insets/margins.
    const layout = (spaceHeight: number) => {
      fireEvent(view.getByTestId("recording-viewfinder-space"), "layout", {
        nativeEvent: { layout: { x: 0, y: 0, width: availableWidth, height: spaceHeight } },
      });
      const frame = StyleSheet.flatten(view.getByTestId("recording-viewfinder").props.style);
      expect(frame.height).toBeGreaterThan(0);
      expect(frame.height).toBeLessThanOrEqual(spaceHeight);
      expect(frame.width).toBeLessThanOrEqual(availableWidth);
      expect(frame.width / frame.height).toBeCloseTo(ratio);
      expect(view.getByLabelText("overlay.recording.stop")).toBeTruthy();
      expect(view.getByLabelText("overlay.recording.pause")).toBeTruthy();
    };
    layout(remainingHeight);
    fireEvent.press(view.getByLabelText("overlay.recording.expandTelemetry"));
    expect(StyleSheet.flatten(view.getByTestId("recording-viewfinder-space").props.style).maxHeight)
      .toBe(width > height ? undefined : 210);
    layout(width > height ? remainingHeight : remainingHeight / 2);
    fireEvent.press(view.getByLabelText("overlay.recording.collapseTelemetry"));
    layout(remainingHeight);
    // Resizing must not recreate the native recorder or start a new recording.
    expect(mockStartCamera).toHaveBeenCalledTimes(1);
    view.unmount();
  });


  it.each([
    { params: {}, expected: OrientationLock.DEFAULT },
    { params: { landscapeMode: "false" }, expected: OrientationLock.DEFAULT },
    { params: { landscapeMode: "true" }, expected: OrientationLock.LANDSCAPE },
    { params: { previewOnly: "true", autoRecord: "false" }, expected: OrientationLock.DEFAULT },
  ])("applies recording orientation on focus and restores portrait on exit (%#)", async ({ params, expected }) => {
    mockRouteParams = params as Record<string, string>;
    const view = render(<WorkoutRecordPage />);
    await waitFor(() => expect(mockOrientationLock).toHaveBeenCalledWith(expected));
    view.unmount();
    expect(mockOrientationLock).toHaveBeenLastCalledWith(OrientationLock.PORTRAIT_UP);
  });

  it("reports a rejected orientation request without failing the recording screen", async () => {
    const error = new Error("Orientation unavailable");
    mockOrientationLock.mockRejectedValueOnce(error);
    const warn = jest.spyOn(console, "warn").mockImplementation(() => {});
    const view = render(<WorkoutRecordPage />);
    await waitFor(() => expect(warn).toHaveBeenCalledWith("Recording screen orientation failed", error));
    await waitFor(() => expect(view.getByLabelText("overlay.recording.stop")).toBeTruthy());
    view.unmount();
    expect(mockOrientationLock).toHaveBeenLastCalledWith(OrientationLock.PORTRAIT_UP);
  });

  it("adapts portrait to landscape and back during recording without restarting capture", async () => {
    const rn = require("react-native");
    const dimensions = jest.spyOn(rn, "useWindowDimensions");
    dimensions.mockReturnValue({ width: 390, height: 844, scale: 3, fontScale: 1 });
    const view = render(<WorkoutRecordPage />);
    await waitFor(() => expect(view.getByLabelText("overlay.recording.stop")).toBeTruthy());
    const checkRatio = (width: number, height: number, ratio: number) => {
      fireEvent(view.getByTestId("recording-viewfinder-space"), "layout", {
        nativeEvent: { layout: { x: 0, y: 0, width, height } },
      });
      const frame = StyleSheet.flatten(view.getByTestId("recording-viewfinder").props.style);
      expect(frame.width / frame.height).toBeCloseTo(ratio);
      expect(frame.height).toBeLessThanOrEqual(height);
      expect(view.getByLabelText("overlay.recording.stop")).toBeTruthy();
    };
    checkRatio(358, 560, 9 / 16);
    dimensions.mockReturnValue({ width: 844, height: 390, scale: 3, fontScale: 1 });
    view.rerender(<WorkoutRecordPage />);
    checkRatio(590, 307, 16 / 9);
    dimensions.mockReturnValue({ width: 390, height: 844, scale: 3, fontScale: 1 });
    view.rerender(<WorkoutRecordPage />);
    checkRatio(358, 560, 9 / 16);
    expect(mockStartCamera).toHaveBeenCalledTimes(1);
    expect(mockOrientationLock).toHaveBeenCalledTimes(1);
    expect(mockCameraMount).toHaveBeenCalledTimes(1);
    expect(mockCameraUnmount).not.toHaveBeenCalled();
    view.unmount();
  });


  it.each(["true", "false"])("uses a large landscape viewfinder and a separate telemetry column (autoRecord=%s)", async (autoRecord) => {
    const rn = require("react-native");
    jest.spyOn(rn, "useWindowDimensions").mockReturnValue({ width: 844, height: 390, scale: 3, fontScale: 1 });
    mockRouteParams = { autoRecord };
    const view = render(<WorkoutRecordPage />);
    const control = autoRecord === "true" ? "overlay.recording.stop" : "Start Recording";
    await waitFor(() => expect(view.getByLabelText(control)).toBeTruthy());
    expect(StyleSheet.flatten(view.getByTestId("recording-chrome").props.style).flexDirection).toBe("row");
    const body = view.getByTestId("recording-body");
    expect(StyleSheet.flatten(body.props.style).flexDirection).toBe("row");
    const cameraArea = view.getByTestId("recording-viewfinder-space");
    const sidebar = view.getByTestId("recording-sidebar");
    const parentTestID = (node: typeof cameraArea) => {
      const ownID = node.props.testID;
      let parent = node.parent;
      while (parent && (!parent.props.testID || parent.props.testID === ownID)) parent = parent.parent;
      return parent?.props.testID;
    };
    expect(parentTestID(cameraArea)).toBe("recording-body");
    expect(parentTestID(sidebar)).toBe("recording-body");
    expect(within(sidebar).getByLabelText(control)).toBeTruthy();

    const measureCamera = (width: number) => {
      fireEvent(cameraArea, "layout", { nativeEvent: { layout: { x: 0, y: 0, width, height: 307 } } });
      return StyleSheet.flatten(view.getByTestId("recording-viewfinder").props.style);
    };
    const collapsed = measureCamera(590);
    expect(collapsed.height).toBeCloseTo(307);
    expect(collapsed.width).toBeGreaterThan(540);

    fireEvent.press(view.getByLabelText("overlay.recording.expandTelemetry"));
    expect(within(sidebar).getByTestId("recording-telemetry")).toBeTruthy();
    // A narrower camera column may reduce width, but telemetry never takes its height.
    const expanded = measureCamera(432);
    expect(expanded.width).toBeCloseTo(432);
    expect(expanded.height).toBeGreaterThan(240);
    expect(within(sidebar).getByLabelText(control)).toBeTruthy();
    fireEvent.press(view.getByLabelText("overlay.recording.collapseTelemetry"));
    expect(measureCamera(590).height).toBeCloseTo(collapsed.height);
    expect(mockCameraMount).toHaveBeenCalledTimes(1);
    expect(mockCameraUnmount).not.toHaveBeenCalled();
    expect(mockStartCamera).toHaveBeenCalledTimes(autoRecord === "true" ? 1 : 0);
    view.unmount();
  });

});
