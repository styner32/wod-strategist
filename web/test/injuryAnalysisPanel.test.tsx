import { createElement } from "react";
import { act, create } from "react-test-renderer";
import { environmentManager, QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { api } from "../src/api/client";
import type { AnalysisResult, InjuryAnalysisStatus } from "../src/api/history";
import { InjuryAnalysisPanel } from "../src/history/components/InjuryAnalysisPanel";

jest.mock("react", () => jest.requireActual("../../node_modules/react"));
jest.mock("../src/api/client", () => ({ api: { get: jest.fn(), post: jest.fn() } }));
jest.mock("../src/history/components/AnalysisMarkdown", () => ({
  AnalysisMarkdown: ({ text }: { text: string }) => text,
}));

const sessionId = "WOD-20261222-TEST";
const record = {
  session_id: sessionId, profile_id: 7, status: "COMPLETED", archived_at: null,
  injury_output: "이전에 저장한 관찰 내용",
} as AnalysisResult;
const failed: InjuryAnalysisStatus = {
  status: "failed", available: true, run_id: "first", injuries: ["Left Knee"],
};
const get = jest.mocked(api.get);
const post = jest.mocked(api.post);
let client: QueryClient;
let tree: ReturnType<typeof create>;
let wasServer: boolean;

beforeEach(() => {
  jest.useFakeTimers();
  wasServer = environmentManager.isServer();
  environmentManager.setIsServer(() => false);
  client = new QueryClient({ defaultOptions: { queries: { gcTime: Infinity, refetchIntervalInBackground: true } } });
  get.mockReset().mockResolvedValue(failed);
  post.mockReset().mockResolvedValue({ task_id: "next", session_id: sessionId });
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
    tree = create(createElement(QueryClientProvider, { client }, createElement(InjuryAnalysisPanel, { analysis })));
  });
  await advance();
}
function button(label: string) {
  const match = tree.root.findAllByType("button").find(b => b.props.children === label);
  expect(match).toBeDefined();
  expect(match!.props.disabled).not.toBe(true);
  return match!;
}

it("submits a failed run once, preserves the prior result, and refreshes the session after completion", async () => {
  const session = ["session-analysis", sessionId];
  const legacy = ["analysis", sessionId];
  client.setQueryData(session, { analysis: record });
  client.setQueryData(legacy, [record]);
  await mount();
  expect(get).toHaveBeenCalledWith(`/sessions/${sessionId}/injury-status?profile_id=7`);
  const next = { ...failed, run_id: "next" };
  get.mockResolvedValueOnce({ ...next, status: "pending" })
    .mockResolvedValueOnce({ ...next, status: "running" })
    .mockResolvedValue({ ...next, status: "completed" });
  const retry = button("부상 분석 재시도");
  await act(async () => {
    retry.props.onClick();
    retry.props.onClick();
  });
  await advance();
  expect(post).toHaveBeenCalledTimes(1);
  expect(post).toHaveBeenCalledWith(`/sessions/${sessionId}/injury-analysis/resume`, {
    profile_id: 7, expected_run_id: failed.run_id,
  });
  expect(tree.root.findAllByType("button")).toHaveLength(0);
  expect(JSON.stringify(tree.toJSON())).toContain(record.injury_output);
  expect(client.getQueryState(session)?.isInvalidated).toBe(false);
  await advance(60_000);
  expect(get).toHaveBeenCalledTimes(4);
  expect(client.getQueryState(session)?.isInvalidated).toBe(true);
  expect(client.getQueryState(legacy)?.isInvalidated).toBe(true);
  expect(tree.root.findAllByType("button")).toHaveLength(0);
});

it("refreshes the result when another tab already completed a retry", async () => {
  const session = ["session-analysis", sessionId];
  client.setQueryData(session, { analysis: record });
  await mount();
  post.mockRejectedValueOnce({ status: 409, error_code: "INJURY_ANALYSIS_STALE" });
  get.mockResolvedValue({ ...failed, run_id: "newer", status: "completed" });
  await act(async () => button("부상 분석 재시도").props.onClick());
  await advance(30_000);
  expect(post).toHaveBeenCalledTimes(1);
  expect(get).toHaveBeenCalledTimes(2);
  expect(client.getQueryState(session)?.isInvalidated).toBe(true);
  expect(tree.root.findAllByType("button")).toHaveLength(0);
});

it("requires a fresh click against the current failure after a stale retry", async () => {
  await mount();
  post.mockRejectedValueOnce({ status: 409, error_code: "INJURY_ANALYSIS_STALE" });
  get.mockResolvedValue({ ...failed, run_id: "newer" });
  await act(async () => button("부상 분석 재시도").props.onClick());
  await advance();
  expect(post).toHaveBeenCalledTimes(1);
  expect(JSON.stringify(tree.toJSON())).toContain("부상 부위 분석에 실패했습니다.");
  get.mockResolvedValue({ ...failed, run_id: "next", status: "pending" });
  await act(async () => button("부상 분석 재시도").props.onClick());
  await advance();
  expect(post).toHaveBeenCalledTimes(2);
  expect(post).toHaveBeenLastCalledWith(`/sessions/${sessionId}/injury-analysis/resume`, {
    profile_id: 7, expected_run_id: "newer",
  });
});

it("restarts only status reads after polling expires or the network fails", async () => {
  get.mockResolvedValue({ ...failed, status: "running" });
  await mount();
  await advance(500_000);
  get.mockRejectedValueOnce(new Error("offline")).mockResolvedValue(failed);
  await act(async () => button("다시 조회").props.onClick());
  await advance();
  await act(async () => button("다시 조회").props.onClick());
  await advance();
  expect(button("부상 분석 재시도")).toBeDefined();
  expect(post).not.toHaveBeenCalled();
});

it("keeps untracked legacy results readable without offering a paid retry", async () => {
  get.mockResolvedValue({ status: "none", run_id: "", available: true, injuries: [] });
  await mount({ ...record, session_id: "P7-WOD-2026-10-08-09-41" });
  await advance(60_000);
  expect(get).toHaveBeenCalledTimes(1);
  expect(JSON.stringify(tree.toJSON())).toContain(record.injury_output);
  expect(tree.root.findAllByType("button")).toHaveLength(0);
});

it("renders nothing and stops polling for a session without injury inputs", async () => {
  get.mockResolvedValue({ status: "none", run_id: "", available: false, injuries: [] });
  await mount({ ...record, injury_output: undefined });
  await advance(60_000);
  expect(get).toHaveBeenCalledTimes(1);
  expect(tree.toJSON()).toBeNull();
});

it.each(["archived_at", "automatic_processing_cancelled_at"])("shows stored output only when %s is set", async key => {
  client.setQueryData(["injury-status", sessionId, 7], failed);
  await mount({ ...record, [key]: "2026-12-22T12:00:00Z" });
  expect(get).not.toHaveBeenCalled();
  expect(JSON.stringify(tree.toJSON())).toContain(record.injury_output);
  expect(tree.root.findAllByType("button")).toHaveLength(0);
});
