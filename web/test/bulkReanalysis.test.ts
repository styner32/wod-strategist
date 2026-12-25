import { requestChunkReanalyses } from "../src/history/bulkReanalysis";

const mockFetch = jest.fn();
const originalFetch = global.fetch;

function respond(status: number, body: unknown) {
  mockFetch.mockResolvedValueOnce({ status, ok: status < 400, json: async () => body });
}

beforeEach(() => {
  mockFetch.mockReset();
  global.fetch = mockFetch;
  Object.defineProperty(global, "crypto", { configurable: true, value: { randomUUID: () => "request-id" } });
});

afterEach(() => {
  global.fetch = originalFetch;
});

it("preserves FEATURE_PAUSED and never retries a paused batch as individual requests", async () => {
  respond(409, { error_code: "FEATURE_PAUSED", error: "paused" });
  await expect(requestChunkReanalyses("session", [1, 2, 3])).rejects.toMatchObject({
    status: 409, code: "FEATURE_PAUSED", message: "paused",
  });
  expect(mockFetch).toHaveBeenCalledTimes(1);
});

it("stops an older server's sequential fallback at the first paused response", async () => {
  respond(404, { error: "route missing" });
  respond(202, { run_id: 4, task_id: "task", status: "QUEUED" });
  respond(409, { error_code: "FEATURE_PAUSED", error: "paused" });
  const result = await requestChunkReanalyses("session", [1, 2, 3]);
  expect(result.paused).toBe(true);
  expect(result.queuedRuns.map(run => run.runId)).toEqual([4]);
  expect(result.failures.map(item => item.chunkId)).toEqual([2, 3]);
  expect(mockFetch).toHaveBeenCalledTimes(3);
});

it("does not repeat an ambiguous failed batch", async () => {
  respond(503, { error: "temporarily unavailable" });
  await expect(requestChunkReanalyses("session", [1, 2])).rejects.toMatchObject({ status: 503 });
  expect(mockFetch).toHaveBeenCalledTimes(1);
});
