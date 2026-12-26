import { useQuery, useQueryClient } from "@tanstack/react-query";
import { api } from "../api/client";

const queryKey = ["processing-capabilities"];

interface ProcessingCapabilities {
  legacy_processing_enabled: boolean;
  chunk_reanalysis_enabled?: boolean;
}

export function useLegacyProcessing() {
  const client = useQueryClient();
  const query = useQuery({
    queryKey,
    queryFn: () => api.get<ProcessingCapabilities>("/processing-capabilities"),
    staleTime: 30_000,
    retry: false,
  });
  const legacyEnabled = query.data?.legacy_processing_enabled;
  const chunkEnabled = query.data?.chunk_reanalysis_enabled ?? legacyEnabled;
  return {
    enabled: legacyEnabled === true,
    paused: legacyEnabled === false,
    chunkReanalysisEnabled: chunkEnabled === true,
    chunkReanalysisPaused: chunkEnabled === false,
    markPaused: () =>
      client.setQueryData<ProcessingCapabilities>(queryKey, (previous) => ({
        legacy_processing_enabled: false,
        ...(previous?.chunk_reanalysis_enabled !== undefined
          ? { chunk_reanalysis_enabled: previous.chunk_reanalysis_enabled }
          : {}),
      })),
    markChunkReanalysisPaused: () =>
      client.setQueryData<ProcessingCapabilities>(queryKey, (previous) => ({
        legacy_processing_enabled: previous?.legacy_processing_enabled ?? false,
        chunk_reanalysis_enabled: false,
      })),
  };
}
