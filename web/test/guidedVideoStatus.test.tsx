import { createElement } from "react";
import { act, create, type ReactTestInstance } from "react-test-renderer";
import { environmentManager, QueryClient, QueryClientProvider, QueryObserver } from "@tanstack/react-query";
import { api } from "../src/api/client";
import type { AnalysisResult, HardsubStatus } from "../src/api/history";
import { GuidedVideoStatus, type GuidedVideoStatusProps } from "../src/history/components/GuidedVideoStatus";

jest.mock("react", () => jest.requireActual("../../node_modules/react"));
jest.mock("../src/api/client", () => ({ api: { get: jest.fn(), post: jest.fn() } }));

const sessionId = "WOD-20261218-TEST";
const record = {
  session_id: sessionId, profile_id: 7, status: "COMPLETED", archived_at: null,
  updated_at: "2026-12-18T00:00:00Z", available_videos: ["merged"],
} as AnalysisResult;
const failed: HardsubStatus = { status: "failed", available: false, enable_tts: true, run_id: "first" };
const get = jest.mocked(api.get);
const post = jest.mocked(api.post);
let client: QueryClient;
let tree: ReturnType<typeof create>;
let wasServer: boolean;

beforeEach(() => {
  jest.useFakeTimers({ now: new Date("2026-12-19T00:00:00Z") });
  wasServer = environmentManager.isServer();
  environmentManager.setIsServer(() => false);
  client = new QueryClient({ defaultOptions: { queries: { gcTime: Infinity, refetchIntervalInBackground: true } } });
  get.mockReset().mockResolvedValue(failed);
  post.mockReset().mockResolvedValue({ task_id: "task", session_id: sessionId });
});
afterEach(async () => {
  await act(async () => tree.unmount());
  client.clear();
  environmentManager.setIsServer(() => wasServer);
  jest.useRealTimers();
});

async function advance(ms = 0) {
  await act(async () => { await jest.advanceTimersByTimeAsync(ms); });
}
async function mount(props: Partial<GuidedVideoStatusProps> = {}) {
  await act(async () => {
    tree = create(
      createElement(
        QueryClientProvider,
        { client },
        createElement(GuidedVideoStatus, { analysis: record, ...props }),
      ),
    );
  });
  await advance();
}
function findButton(label: string): ReactTestInstance {
  const buttons = tree.root.findAllByType("button");
  const match = buttons.find((b) => b.props.children === label);
  expect(match).toBeDefined();
  return match!;
}
async function click(label: string) {
  const button = findButton(label);
  expect(button.props.disabled).not.toBe(true);
  await act(async () => button.props.onClick());
  await advance();
}

it("retries the failed run with its original narration and refreshes only the Guided video on completion", async () => {
  const guided = ["video-url", sessionId, 7, "hardsubbed"];
  const original = ["video-url", sessionId, 7, "merged"];
  const session = ["session-analysis", sessionId];
  client.setQueryData(original, "original.mp4");
  client.setQueryData(guided, "previous.mp4");
  client.setQueryData(session, { analysis: record });
  const fetchUrl = jest.fn(async () => "new.mp4");
  const observer = new QueryObserver(client, { queryKey: guided, queryFn: fetchUrl, staleTime: Infinity });
  const unsubscribe = observer.subscribe(() => {});
  get.mockResolvedValueOnce({ ...failed, available: true });
  await mount({ analysis: { ...record, available_videos: ["merged", "hardsubbed"] } });
  expect(get).toHaveBeenCalledWith(`/sessions/${sessionId}/hardsub-status?profile_id=7`);
  const run = { ...failed, run_id: "next", available: true };
  get.mockResolvedValueOnce({ ...run, status: "pending" })
    .mockResolvedValueOnce({ ...run, status: "running" })
    .mockResolvedValue({ ...run, status: "completed" });
  await click("자막 영상 재시도");
  expect(post).toHaveBeenCalledWith("/generate-hardsub", { session_id: sessionId, profile_id: 7, enable_tts: true });
  expect(tree.root.findAllByType("button")).toHaveLength(0);
  expect(fetchUrl).not.toHaveBeenCalled();
  await advance(60_000);
  expect(get).toHaveBeenCalledTimes(4);
  expect(post).toHaveBeenCalledTimes(1);
  expect(client.getQueryData(guided)).toBe("new.mp4");
  expect(client.getQueryState(original)?.isInvalidated).toBe(false);
  expect(client.getQueryState(session)?.isInvalidated).toBe(true);
  unsubscribe();
});

it("keeps a failed dispatch retryable and recovers a lost status read without another POST", async () => {
  get.mockResolvedValue({ ...failed, enable_tts: false });
  post.mockRejectedValueOnce(new Error("offline"));
  await mount();
  await click("자막 영상 재시도");
  expect(post).toHaveBeenCalledWith("/generate-hardsub", expect.objectContaining({ enable_tts: false }));
  get.mockRejectedValueOnce(new Error("offline"));
  await click("자막 영상 재시도");
  await click("다시 조회");
  expect(findButton("자막 영상 재시도")).toBeDefined();
  expect(post).toHaveBeenCalledTimes(2);
});

it("does not auto-poll newly published none status and lets the user manually generate with optional TTS", async () => {
  const onAvailabilityChange = jest.fn();
  get.mockResolvedValueOnce({ ...failed, status: "none", run_id: "", enable_tts: false, available: false });
  await mount({
    analysis: { ...record, updated_at: new Date().toISOString() },
    onAvailabilityChange,
  });
  await advance(60_000);
  expect(get).toHaveBeenCalledTimes(1);
  expect(onAvailabilityChange).toHaveBeenCalledWith(false);

  const checkbox = tree.root.findByType("input");
  expect(checkbox.props.checked).toBe(false);

  get.mockResolvedValueOnce({ status: "pending", run_id: "manual-1", available: false, enable_tts: false })
    .mockResolvedValue({ status: "completed", run_id: "manual-1", available: true, enable_tts: false });
  await click("자막 영상 생성");
  expect(post).toHaveBeenCalledWith("/generate-hardsub", {
    session_id: sessionId,
    profile_id: 7,
    enable_tts: false,
  });

  await advance(60_000);
  expect(onAvailabilityChange).toHaveBeenLastCalledWith(true);
});

it("posts enable_tts true when the TTS checkbox is enabled before manual generation", async () => {
  get.mockResolvedValueOnce({ status: "none", run_id: "", available: false, enable_tts: false });
  get.mockResolvedValue({ status: "pending", run_id: "manual-tts", available: false, enable_tts: true });
  await mount();
  const checkbox = tree.root.findByType("input");
  await act(async () => checkbox.props.onChange({ target: { checked: true } }));
  await click("자막 영상 생성");
  expect(post).toHaveBeenCalledWith("/generate-hardsub", {
    session_id: sessionId,
    profile_id: 7,
    enable_tts: true,
  });
});

it("shows switch and download controls without posting when a guided video is already available", async () => {
  const onSelectKind = jest.fn();
  const onAvailabilityChange = jest.fn();
  get.mockResolvedValue({ status: "completed", run_id: "done-1", available: true, enable_tts: false });
  await mount({
    analysis: { ...record, available_videos: ["merged", "hardsubbed"] },
    effectiveVideoKind: "merged",
    onSelectKind,
    onAvailabilityChange,
  });
  await advance(60_000);
  expect(get).toHaveBeenCalledTimes(1);
  expect(post).not.toHaveBeenCalled();
  expect(onAvailabilityChange).toHaveBeenCalledWith(true);

  await click("자막 영상 보기");
  expect(onSelectKind).toHaveBeenCalledWith("hardsubbed");

  get.mockResolvedValueOnce({
    session_id: sessionId,
    kind: "hardsubbed",
    download_url: "https://storage.test/hardsubbed.mp4",
    filename: "guided.mp4",
    expires_at: "2026-12-19T01:00:00Z",
  });
  await click("자막 영상 다운로드");
  expect(get).toHaveBeenLastCalledWith(`/video-download/${sessionId}?profile_id=7&kind=hardsubbed`);
});

it("resumes status reads after the polling budget expires without posting another job", async () => {
  get.mockResolvedValue({ ...failed, status: "running" });
  await mount();
  await advance(500_000);
  get.mockResolvedValue(failed);
  await click("다시 조회");
  expect(findButton("자막 영상 재시도")).toBeDefined();
  expect(post).not.toHaveBeenCalled();
});

it.each(["archived_at", "automatic_processing_cancelled_at"])("ignores sessions with %s", async key => {
  await mount({ analysis: { ...record, [key]: record.updated_at } });
  expect(get).not.toHaveBeenCalled();
  expect(tree.toJSON()).toBeNull();
});
