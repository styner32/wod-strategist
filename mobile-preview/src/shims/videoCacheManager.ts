export type VideoKind = "merged" | "hardsubbed" | "encoded";

export interface CachedVideoItem {
  sessionId: string;
  kind: VideoKind;
  filename: string;
  uri: string;
  sizeBytes: number;
  modifiedTime: number;
}

export interface VideoCacheStats {
  count: number;
  totalSizeBytes: number;
  formattedSize: string;
}

export interface DownloadTaskHandle {
  promise: Promise<string | null>;
  cancel: () => Promise<void>;
}

export const DEFAULT_MAX_CACHE_BYTES = 1.5 * 1024 * 1024 * 1024;
export const DEFAULT_MAX_CACHE_AGE_DAYS = 14;

export function formatBytes(bytes: number): string {
  if (bytes <= 0) return "0 B";
  if (bytes >= 1024 * 1024 * 1024) {
    return `${(bytes / (1024 * 1024 * 1024)).toFixed(2)} GB`;
  }
  if (bytes >= 1024 * 1024) return `${(bytes / (1024 * 1024)).toFixed(1)} MB`;
  if (bytes >= 1024) return `${(bytes / 1024).toFixed(1)} KB`;
  return `${bytes} B`;
}

export function getVideoCacheDir(): string {
  return "";
}

export function getVideoCacheFilename(
  sessionId: string,
  kind: VideoKind = "merged",
): string {
  return `${sessionId}_${kind}.mp4`;
}

export function getVideoCacheUri(): string {
  return "";
}

export async function ensureCacheDirExists(): Promise<void> {}

export async function isSessionVideoCached(): Promise<boolean> {
  return false;
}

export async function getCachedVideoUri(): Promise<string | null> {
  return null;
}

export function startProgressiveVideoDownload(): DownloadTaskHandle {
  return {
    promise: Promise.resolve(null),
    cancel: async () => {},
  };
}

export async function listCachedVideos(): Promise<CachedVideoItem[]> {
  return [];
}

export async function getVideoCacheStats(): Promise<VideoCacheStats> {
  return { count: 0, totalSizeBytes: 0, formattedSize: "0 B" };
}

export async function deleteCachedVideo(): Promise<void> {}
export async function clearAllVideoCache(): Promise<number> {
  return 0;
}
export async function pruneVideoCacheIfNeeded(): Promise<void> {}
