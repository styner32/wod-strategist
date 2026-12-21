export type VideoStatus =
  | "RECORDED"
  | "ENCODING"
  | "ENCODED"
  | "UPLOADING"
  | "UPLOADED";

export interface VideoItem {
  id: string;
  rawUri: string;
  compressedUri?: string;
  compressedSize?: number;
  sessionId: string;
  workoutType: string;
  movements: string[];
  injuries: string[];
  status: VideoStatus;
  progress: number;
  error?: string;
  createdAt: number;
  profileId: number;
  gallerySaved: boolean;
}

export interface EnqueueMetadata {
  sessionId: string;
  workoutType: string;
  movements: string[];
  injuries: string[];
  profileId: number;
}

const emptyState = {
  items: [] as VideoItem[],
  enqueue: () => "",
  startEncoding: () => {},
  startUpload: () => {},
  cancelUpload: () => {},
  remove: () => {},
  dismiss: () => {},
  saveToGallery: async () => false,
  _updateItem: () => {},
};

type QueueState = typeof emptyState;

export function useVideoQueue<T = QueueState>(
  selector?: (state: QueueState) => T,
): T {
  return selector ? selector(emptyState) : (emptyState as unknown as T);
}

useVideoQueue.getState = () => emptyState;
useVideoQueue.setState = () => {};
useVideoQueue.subscribe = () => () => {};

export function useQueueCount(): number {
  return 0;
}
