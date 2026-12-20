export interface CacheItem {
  name: string;
  isDirectory: boolean;
  sizeBytes: number;
}

export const scanAllStorage = async (): Promise<string> =>
  "Storage scanner is disabled in web preview.";
export const extractCacheToDocuments = async (): Promise<number> => 0;
export const extractDirToDocuments = async (): Promise<number> => 0;
export const listItemsByRelPath = async (): Promise<CacheItem[]> => [];
export const deleteItemByRelPath = async (): Promise<void> => {};
export const deleteAllByRelPath = async (): Promise<number> => 0;
export const getContainerDirs = async (): Promise<
  { name: string; path: string }[]
> => [];
export const runStorageScanAndShare = async (): Promise<void> => {};
