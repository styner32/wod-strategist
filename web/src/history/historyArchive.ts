import type { InfiniteData, QueryClient } from "@tanstack/react-query";
import type { AnalysisResult, SessionAnalysisResponse } from "../api/history";

const archiveQueryPrefixes = [
  "history-infinite", "history-stretches", "analysis", "session-analysis",
  "related-wods", "performance-benchmarks", "workout-progress", "wod-training",
  "wod-training-load", "analysis-enrichment", "session-reanalyses", "session-reanalysis",
  "chunk-reanalyses", "chunk-reanalysis", "recognition-evaluation", "recognition-reviews",
  "recognition-review", "activity-summary", "sensor-timeline", "chunks",
] as const;

export const cancelArchiveQueries = (client: QueryClient) => Promise.all(
  archiveQueryPrefixes.map(key => client.cancelQueries({ queryKey: [key] })),
);

/** Apply only after the server accepts the mutation; canceled fetches cannot restore stale rows. */
export async function refreshArchiveQueries(client: QueryClient, result: AnalysisResult, archived: boolean) {
  await cancelArchiveQueries(client);
  const patch = (row: AnalysisResult): AnalysisResult => row.id === result.id
    ? { ...row, archived_at: archived ? row.archived_at ?? new Date().toISOString() : null }
    : row;
  client.setQueryData<AnalysisResult[]>(["analysis", result.session_id], rows => rows?.map(patch));
  client.setQueryData<SessionAnalysisResponse>(["session-analysis", result.session_id], data => data
    ? { ...data, analysis: data.analysis ? patch(data.analysis) : data.analysis }
    : data);
  for (const query of client.getQueryCache().findAll({ queryKey: ["history-infinite"] })) {
    const archiveView = query.queryKey[2] === "archived";
    client.setQueryData<InfiniteData<AnalysisResult[]>>(query.queryKey, data => data
      ? { ...data, pages: data.pages.map(page => page.filter(row => row.id !== result.id || archiveView === archived).map(patch)) }
      : data);
  }
  await Promise.all(archiveQueryPrefixes.map(key => client.invalidateQueries({ queryKey: [key] })));
}

const RETURNABLE_MISSING_FILTERS = new Set(["any", "effort", "performance"]);

export function historyLocation(
  profileId?: number | null,
  archived = false,
  missing?: string | null,
) {
  const params = new URLSearchParams();
  if (profileId) params.set("profile_id", String(profileId));
  if (archived) {
    params.set("archived", "true");
  } else if (missing && RETURNABLE_MISSING_FILTERS.has(missing)) {
    params.set("missing", missing);
  }
  return `/${params.size ? `?${params}` : ""}`;
}

export function historyScrollKey(
  profileId?: number | null,
  archived = false,
  missing?: string | null,
): string {
  return `wod.historyScroll:${profileId ?? "none"}:${archived ? "archived" : "active"}:${missing || "all"}`;
}

function getSessionStorage(): Storage | null {
  try {
    if (
      typeof window !== "undefined" &&
      "sessionStorage" in window &&
      window.sessionStorage
    ) {
      return window.sessionStorage;
    }
    if (typeof sessionStorage !== "undefined") {
      return sessionStorage;
    }
  } catch {
    return null;
  }
  return null;
}

export function saveHistoryScrollPosition(key: string): void {
  const storage = getSessionStorage();
  if (!storage || typeof window === "undefined") return;
  const scrollY =
    typeof window.scrollY === "number" && Number.isFinite(window.scrollY)
      ? window.scrollY
      : 0;
  try {
    if (scrollY > 0) {
      storage.setItem(key, String(Math.round(scrollY)));
    } else {
      storage.removeItem(key);
    }
  } catch {
    // Ignore storage quota or private browsing errors.
  }
}

export function consumeHistoryScrollPosition(key: string): number | null {
  const storage = getSessionStorage();
  if (!storage) return null;
  try {
    const raw = storage.getItem(key);
    if (!raw) return null;
    storage.removeItem(key);
    const parsed = Number(raw);
    return Number.isFinite(parsed) && parsed > 0 ? parsed : null;
  } catch {
    return null;
  }
}

export const historyStatusLabel = (status: string) => status.toUpperCase() === "CANCELLED" ? "중단됨" : status;
