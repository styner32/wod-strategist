import { createElement } from "react";
import { act, create } from "react-test-renderer";
import { environmentManager, QueryClient, QueryClientProvider, QueryObserver } from "@tanstack/react-query";
import { api } from "../src/api/client";
import type { AnalysisResult, HardsubStatus } from "../src/api/history";
import { GuidedVideoStatus } from "../src/history/components/GuidedVideoStatus";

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
async function mount(analysis = record) {
  await act(async () => {
    tree = create(createElement(QueryClientProvider, { client }, createElement(GuidedVideoStatus, { analysis })));
  });
  await advance();
}
async function click(label: string) {
  const button = tree.root.findByType("button");
  expect(button.props.children).toBe(label);
  expect(button.props.disabled).toBe(false);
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
  await mount({ ...record, available_videos: ["merged", "hardsubbed"] });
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
  expect(tree.root.findByType("button").props.children).toBe("자막 영상 재시도");
  expect(post).toHaveBeenCalledTimes(2);
});

it.each(["none", "skipped", "completed"])("stops polling historical %s runs", async status => {
  get.mockResolvedValue({ ...failed, status, available: status === "completed" });
  await mount();
  await advance(60_000);
  expect(get).toHaveBeenCalledTimes(1);
  expect(tree.toJSON()).toBeNull();
});

it("checks once more for a newly published analysis whose automatic job has not appeared yet", async () => {
  get.mockResolvedValue({ ...failed, status: "none", run_id: "" });
  await mount({ ...record, updated_at: new Date().toISOString() });
  await advance(60_000);
  expect(get).toHaveBeenCalledTimes(2);
  expect(tree.toJSON()).toBeNull();
});

it("resumes status reads after the polling budget expires without posting another job", async () => {
  get.mockResolvedValue({ ...failed, status: "running" });
  await mount();
  await advance(500_000);
  get.mockResolvedValue(failed);
  await click("다시 조회");
  expect(tree.root.findByType("button").props.children).toBe("자막 영상 재시도");
  expect(post).not.toHaveBeenCalled();
});

it.each(["archived_at", "automatic_processing_cancelled_at"])("ignores sessions with %s", async key => {
  await mount({ ...record, [key]: record.updated_at });
  expect(get).not.toHaveBeenCalled();
  expect(tree.toJSON()).toBeNull();
});
