import { ApiError, isFeaturePaused } from "../api/client";
import { historyApi, type ReanalysisStatus } from "../api/history";

export interface BulkReanalysisResult {
  requestedChunkIds: number[];
  queuedRuns: Array<{ chunkId: number; runId: number; taskId: string; status: ReanalysisStatus }>;
  failures: Array<{ chunkId: number; message: string }>;
  paused?: boolean;
}

export async function requestChunkReanalyses(
  sessionId: string,
  requestedChunkIds: number[],
): Promise<BulkReanalysisResult> {
  try {
    const batch = await historyApi.createBatchChunkReanalysis(sessionId, requestedChunkIds, crypto.randomUUID());
    return {
      requestedChunkIds,
      queuedRuns: (batch.queued_runs ?? []).map(item => ({
        chunkId: item.chunk_id,
        runId: item.run_id,
        taskId: item.task_id,
        status: item.status,
      })),
      failures: (batch.failures ?? []).map(item => ({ chunkId: item.chunk_id, message: item.error })),
    };
  } catch (error) {
    // Only an older API without the batch route should receive individual requests.
    if (!(error instanceof ApiError) || isFeaturePaused(error) || ![404, 405].includes(error.status)) {
      throw error;
    }
  }

  const result: BulkReanalysisResult = { requestedChunkIds, queuedRuns: [], failures: [] };
  for (const [index, chunkId] of requestedChunkIds.entries()) {
    try {
      const run = await historyApi.createChunkReanalysis(sessionId, chunkId, crypto.randomUUID());
      result.queuedRuns.push({ chunkId, runId: run.run_id, taskId: run.task_id, status: run.status });
    } catch (error) {
      const message = error instanceof Error ? error.message : "요청에 실패했습니다.";
      result.failures.push({ chunkId, message });
      result.paused = isFeaturePaused(error);
      if (result.paused || (error instanceof ApiError && [429, 503].includes(error.status))) {
        for (const id of requestedChunkIds.slice(index + 1)) {
          result.failures.push({ chunkId: id, message: `요청 중단 · ${message}` });
        }
        break;
      }
    }
  }
  return result;
}
