jest.mock("react", () => jest.requireActual("../../node_modules/react"));
import { createElement } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { api } from "../src/api/client";
import { useLegacyProcessing } from "../src/history/useLegacyProcessing";

const { act, create } = require("react-test-renderer");

async function renderHookState(response: Record<string, boolean>) {
  jest.spyOn(api, "get").mockResolvedValueOnce(response);
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: Infinity } } });
  let latest: ReturnType<typeof useLegacyProcessing> | undefined;
  function Probe() {
    latest = useLegacyProcessing();
    return null;
  }
  let tree: any;
  await act(async () => {
    tree = create(createElement(QueryClientProvider, { client }, createElement(Probe)));
  });
  await act(async () => {
    await new Promise((resolve) => setTimeout(resolve, 20));
  });
  return {
    get: () => latest!,
    rerenderFlush: async () => {
      await act(async () => {
        await new Promise((resolve) => setTimeout(resolve, 10));
      });
    },
    cleanup: async () => {
      await act(() => tree.unmount());
      client.clear();
    },
  };
}

beforeEach(() => {
  jest.restoreAllMocks();
});

it("unlocks chunk reanalysis independently when legacy processing is paused", async () => {
  const hook = await renderHookState({ legacy_processing_enabled: false, chunk_reanalysis_enabled: true });
  try {
    expect(hook.get().enabled).toBe(false);
    expect(hook.get().paused).toBe(true);
    expect(hook.get().chunkReanalysisEnabled).toBe(true);
    expect(hook.get().chunkReanalysisPaused).toBe(false);

    await act(async () => {
      hook.get().markChunkReanalysisPaused();
    });
    await hook.rerenderFlush();
    expect(hook.get().paused).toBe(true);
    expect(hook.get().chunkReanalysisEnabled).toBe(false);
    expect(hook.get().chunkReanalysisPaused).toBe(true);
  } finally {
    await hook.cleanup();
  }
});

it("falls back to legacy_processing_enabled when chunk_reanalysis_enabled is omitted", async () => {
  const hook = await renderHookState({ legacy_processing_enabled: true });
  try {
    expect(hook.get().enabled).toBe(true);
    expect(hook.get().chunkReanalysisEnabled).toBe(true);

    await act(async () => {
      hook.get().markPaused();
    });
    await hook.rerenderFlush();
    expect(hook.get().enabled).toBe(false);
    expect(hook.get().chunkReanalysisEnabled).toBe(false);
  } finally {
    await hook.cleanup();
  }
});
