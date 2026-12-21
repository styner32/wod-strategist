import { createElement } from "react";
import { act, create, type ReactTestInstance } from "react-test-renderer";
import type { ChunkAnalysisResult } from "../src/api/history";
import { VideoFeedbackList, type VideoFeedbackListProps } from "../src/history/components/VideoFeedbackList";
import type { HighlightSegment } from "../src/history/highlights";

jest.mock("react", () => jest.requireActual("../../node_modules/react"));

const chunks: ChunkAnalysisResult[] = [
  {
    id: 1,
    session_id: "WOD-20261221-TEST",
    profile_id: 1,
    status: "COMPLETED",
    output: "기본 코칭",
    exercise_type: "Power Clean",
    media_start_secs: 10,
    media_end_secs: 20,
    heart_rate_bpm: 155,
    contextual_coaching: {
      current_chunk_id: 1,
      source_chunk_ids: [],
      sources: [],
      text: { ko: "팔꿈치를 빠르게 돌려 받으세요", en: "Snap elbows fast" },
    },
    capture_assessment: {
      state: "needs_adjustment",
      issue: "framing",
      advice: { ko: "발끝까지 나오게 조정", en: "Keep feet in frame" },
    },
    created_at: "2026-12-21T00:00:00Z",
  },
  {
    id: 2,
    session_id: "WOD-20261221-TEST",
    profile_id: 1,
    status: "COMPLETED",
    output: "[NO_EXERCISE]",
    media_start_secs: 20,
    media_end_secs: 30,
    heart_rate_bpm: 0,
    created_at: "2026-12-21T00:00:00Z",
  },
  {
    id: 3,
    session_id: "WOD-20261221-TEST",
    profile_id: 1,
    status: "COMPLETED",
    output: "미매핑 구간 코칭",
    start_secs: 50,
    end_secs: 60,
    media_start_secs: null,
    media_end_secs: null,
    heart_rate_bpm: 0,
    created_at: "2026-12-21T00:00:00Z",
  },
];

const highlights: HighlightSegment[] = [
  {
    version: 2,
    startSeconds: 10,
    endSeconds: 25,
    startLabel: "0:10",
    endLabel: "0:25",
    type: "mixed_form",
    movement: "Power Clean",
    observations: [
      {
        startSeconds: 10,
        endSeconds: 16,
        startLabel: "0:10",
        endLabel: "0:16",
        type: "positive_form",
        reason: "바벨이 몸에 가깝게 올라감",
        confidence: 0.94,
        verified: true,
      },
      {
        startSeconds: 16,
        endSeconds: 20,
        startLabel: "0:16",
        endLabel: "0:20",
        type: "technique_event",
        reason: "세트 전환",
        confidence: 0.9,
      },
      {
        startSeconds: 20,
        endSeconds: 25,
        startLabel: "0:20",
        endLabel: "0:25",
        type: "form_issue",
        reason: "캐치 시 무릎이 안쪽으로 모임",
        confidence: 0.87,
      },
    ],
  },
];

let tree: ReturnType<typeof create>;

afterEach(async () => {
  if (tree) {
    await act(async () => tree.unmount());
  }
});

async function mount(overrides: Partial<VideoFeedbackListProps> = {}) {
  const props: VideoFeedbackListProps = {
    chunks,
    highlights,
    currentTime: 12,
    isOriginal: true,
    canSeek: true,
    onSeek: jest.fn(),
    onSwitchToOriginal: jest.fn(),
    ...overrides,
  };
  await act(async () => {
    tree = create(createElement(VideoFeedbackList, props));
  });
  return props;
}

function collectText(node: ReactTestInstance): string {
  return node.children
    .map((child) => (typeof child === "string" ? child : collectText(child)))
    .join(" ")
    .replace(/\s+/g, " ");
}

function findButton(label: string): ReactTestInstance {
  const button = tree.root
    .findAllByType("button")
    .find((candidate) => collectText(candidate).trim() === label);
  expect(button).toBeDefined();
  return button!;
}

it("renders realtime feedback and post-hoc outcomes simultaneously without confidence or neutral events", async () => {
  const props = await mount();
  const fullText = collectText(tree.root);

  expect(fullText).toContain("팔꿈치를 빠르게 돌려 받으세요");
  expect(fullText).toContain("연결 코칭");
  expect(fullText).toContain("촬영: 발끝까지 나오게 조정");
  expect(fullText).toContain("관찰 · 좋음");
  expect(fullText).toContain("바벨이 몸에 가깝게 올라감");
  expect(fullText).toContain("관찰 · 아쉬움");
  expect(fullText).toContain("캐치 시 무릎이 안쪽으로 모임");
  expect(fullText).not.toContain("세트 전환");
  expect(fullText).not.toContain("94%");
  expect(fullText).not.toContain("0.94");
  expect(fullText).not.toContain("실시간 피드백 없음");

  const activeRows = tree.root.findAllByProps({ "data-active": "true" });
  expect(activeRows).toHaveLength(2);
  expect(activeRows.map((row) => row.props["data-source"])).toEqual(["realtime", "observed"]);

  const mappedRealtimeButton = activeRows[0].findByType("button");
  await act(async () => mappedRealtimeButton.props.onClick());
  expect(props.onSeek).toHaveBeenCalledWith(10);

  const unmappedRow = tree.root
    .findAllByType("li")
    .find((row) => collectText(row).includes("미매핑 구간 코칭"));
  expect(unmappedRow).toBeDefined();
  expect(unmappedRow!.findByType("button").props.disabled).toBe(true);
});

it("filters by source and toggles empty realtime intervals", async () => {
  await mount();

  await act(async () => findButton("관찰").props.onClick());
  let rows = tree.root.findAllByType("li");
  expect(rows).toHaveLength(2);
  expect(rows.every((row) => row.props["data-source"] === "observed")).toBe(true);

  await act(async () => findButton("실시간").props.onClick());
  rows = tree.root.findAllByType("li");
  expect(rows).toHaveLength(2);

  const checkbox = tree.root.findByType("input");
  await act(async () => checkbox.props.onChange({ target: { checked: true } }));
  rows = tree.root.findAllByType("li");
  expect(rows).toHaveLength(3);
  expect(collectText(tree.root)).toContain("실시간 피드백 없음");
});

it("disables row seeks on non-original video and offers switching back to original", async () => {
  const props = await mount({ isOriginal: false });
  const rows = tree.root.findAllByType("li");
  expect(rows.every((row) => row.findByType("button").props.disabled === true)).toBe(true);

  await act(async () => findButton("원본 영상으로 전환").props.onClick());
  expect(props.onSwitchToOriginal).toHaveBeenCalledTimes(1);
});
