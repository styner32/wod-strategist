import { useQuery, useQueryClient } from "@tanstack/react-query";
import { api } from "../api/client";

const queryKey = ["processing-capabilities"];

export function useLegacyProcessing() {
  const client = useQueryClient();
  const query = useQuery({
    queryKey,
    queryFn: async () => {
      const response = await api.get<{ legacy_processing_enabled: boolean }>("/processing-capabilities");
      return response.legacy_processing_enabled === true;
    },
    staleTime: 30_000,
    retry: false,
  });
  return {
    enabled: query.data === true,
    paused: query.data === false,
    markPaused: () => client.setQueryData(queryKey, false),
  };
}
