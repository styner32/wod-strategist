import { activitySummaryPath, type ActivitySummary, type CaptureAssessment, type ContextualCoaching, type MovementObservations } from "../../shared/activity";
import {
  createUploadTask,
  FileSystemUploadType,
  getInfoAsync,
  uploadAsync,
  UploadProgressData,
} from "expo-file-system/legacy";

import { getToken } from "@/features/auth/storage";
import type { components } from "./schema";
import type { WorkoutType } from "./workoutType";
import type { ConfirmPerformanceRecordsRequest, PerformanceBenchmarksResponse, WorkoutProgressResponse } from "../../shared/workoutProgress";
import type { WorkoutShareContext } from "../../shared/workoutShare";
import { ulid } from "ulid";

const API_BASE_URL =
  process.env.EXPO_PUBLIC_API_URL || "http://localhost:8088/api/v1";

// ==========================================
// Core API Client
// ==========================================

async function notifyUnauthorized(): Promise<void> {
  try {
    // eslint-disable-next-line @typescript-eslint/no-require-imports
    const authStoreModule = require("@/features/auth/useAuthStore");
    authStoreModule.useAuthStore?.getState().handleUnauthorized();
  } catch {
    try {
      const { useAuthStore } = await import("@/features/auth/useAuthStore");
      useAuthStore.getState().handleUnauthorized();
    } catch {}
  }
}

export interface ApiRequestOptions extends RequestInit {
  bodyPayload?: any; // JSON body
}

/**
 * A tiny fetch wrapper that injects the base URL and Authorization header,
 * and automatically parses JSON or throws on errors.
 */
export async function apiClient<T = any>(
  endpoint: string,
  options: ApiRequestOptions = {},
): Promise<T> {
  const { bodyPayload, headers: customHeaders, ...fetchOptions } = options;

  const url = `${API_BASE_URL}${endpoint.startsWith("/") ? endpoint : `/${endpoint}`}`;

  const headers = new Headers(customHeaders);

  // Inject auth token if available
  const token = await getToken();
  if (token) {
    headers.set("Authorization", `Bearer ${token}`);
  }

  if (bodyPayload && !headers.has("Content-Type")) {
    headers.set("Content-Type", "application/json");
  }

  const res = await fetch(url, {
    ...fetchOptions,
    headers,
    body: bodyPayload ? JSON.stringify(bodyPayload) : fetchOptions.body,
  });

  if (res.status === 401) {
    await notifyUnauthorized();
    const err: any = new Error("Unauthorized");
    err.status = 401;
    throw err;
  }

  if (!res.ok) {
    let errorText = res.statusText;
    try {
      errorText = await res.text();
    } catch {}
    const err: any = new Error(
      `API Error [${res.status}]: ${errorText || res.statusText}`,
    );
    err.status = res.status;
    err.body = errorText;
    throw err;
  }

  // Not all responses have JSON bodies (e.g. 204 No Content)
  const contentType = res.headers.get("Content-Type") || "";
  if (contentType.includes("application/json")) {
    return res.json() as Promise<T>;
  }

  return res.text() as Promise<any>;
}

// ==========================================
// API Endpoints
// ==========================================

export interface UploadResult {
  taskId: string;
  sessionId: string;
  chunkId?: string;
  gcsUri?: string;
  sourceGeneration?: string;
}

export interface ChunkUploadResult extends UploadResult {
  chunkId: string;
  gcsUri: string;
  sourceGeneration: string;
}

export interface RecordingMediaChunkIdentity {
  clientChunkId: string;
  captureOrder: number;
}

export interface RecordingMediaManifestChunk {
  chunk_id: string;
  source_generation: string;
}

export interface ProcessWorkoutVideoOptions {
  onProgress?: (progress: number) => void;
  onCancelReady?: (cancel: () => Promise<void>) => void;
  onRetry?: (attempt: number, maxRetries: number, error: unknown) => void;
  movements?: string[];
  injuries?: string[];
  mimeType?: string;
  workoutType?: WorkoutType;
  profileId: number;
  startSecs?: number;
  endSecs?: number;
  heartRateBpm?: number;
  workoutConfidence?: number;
  appearanceHints?: string;
  maxRetries?: number;
  retryDelayMs?: number;
  stepTimeoutMs?: number;
  uploadTimeoutMs?: number;
}

export interface ProcessWorkoutChunkOptions extends ProcessWorkoutVideoOptions {
  clientChunkId: string;
  captureOrder: number;
}

/**
 * Determines whether an error represents a non-retryable 4xx client error
 * (e.g., 400 Bad Request, 401, 403, 404, 422), excluding transient 408 and 429.
 */
export function is4xxError(error: unknown): boolean {
  if (!error) return false;
  const status = (error as any)?.status;
  if (typeof status === "number") {
    return status >= 400 && status < 500 && status !== 408 && status !== 429;
  }
  const message = (error as any)?.message;
  if (typeof message === "string") {
    const match = message.match(/(?:API Error \[|HTTP\s+)(\d{3})/i);
    if (match) {
      const code = parseInt(match[1], 10);
      return code >= 400 && code < 500 && code !== 408 && code !== 429;
    }
    if (message.includes("Unauthorized") || message.includes("Forbidden")) {
      return true;
    }
  }
  return false;
}

/**
 * Extracts HTTP status code from an error if available.
 */
export function getErrorStatusCode(error: unknown): number | null {
  if (!error) return null;
  const status = (error as any)?.status;
  if (typeof status === "number") return status;
  const message = (error as any)?.message;
  if (typeof message === "string") {
    const match = message.match(/(?:API Error \[|HTTP\s+)(\d{3})/i);
    if (match) return parseInt(match[1], 10);
    if (message.includes("Unauthorized")) return 401;
    if (message.includes("Forbidden")) return 403;
  }
  return null;
}

export type UploadUrlResponse = Required<
  components["schemas"]["controllers.CreateUploadURLResponse"]
>;
export type UploadCompleteResponse = Required<
  components["schemas"]["controllers.CompleteUploadResponse"]
>;
type ChunkUploadCompleteResponse = UploadCompleteResponse & {
  chunk_id?: string;
  gcs_uri?: string;
  source_generation?: string;
};

export interface ChunkAnalysisResult {
 capture_assessment?: CaptureAssessment | null;
 contextual_coaching?: ContextualCoaching | null;
 movement_observations?: MovementObservations | null;
  id: number;
  session_id: string;
  status: string;
  output: string;
  exercise_type?: string;
  start_secs?: number;
  end_secs?: number;
  created_at: string;
  updated_at: string;
}

export async function fetchChunkAnalysis(
  sessionId: string,
 signal?: AbortSignal,
): Promise<ChunkAnalysisResult[]> {
  return apiClient<ChunkAnalysisResult[]>(`/chunk-analysis/${sessionId}`, { signal });
}

export async function fetchMovements(): Promise<string[]> {
  return apiClient<string[]>("/movements");
}

export function getWorkoutProgress(sessionId: string, signal?: AbortSignal): Promise<WorkoutProgressResponse> {
  return apiClient(`/sessions/${encodeURIComponent(sessionId)}/workout-progress`, { signal });
}
export function getWorkoutShareContext(sessionId: string, profileId: number, timezone: string, signal?: AbortSignal): Promise<WorkoutShareContext> {
  const params = new URLSearchParams({ profile_id: String(profileId), timezone });
  return apiClient(`/sessions/${encodeURIComponent(sessionId)}/share-context?${params}`, { signal });
}
export function confirmPerformanceRecords(sessionId: string, body: ConfirmPerformanceRecordsRequest): Promise<WorkoutProgressResponse> {
  return apiClient(`/sessions/${encodeURIComponent(sessionId)}/performance-records`, { method: "PUT", bodyPayload: body });
}
export function getPerformanceBenchmarks(profileId: number, movement: string, signal?: AbortSignal): Promise<PerformanceBenchmarksResponse> {
  const params = new URLSearchParams({ profile_id: String(profileId), movement });
  return apiClient(`/performance-benchmarks?${params}`, { signal });
}

export interface MovementGroup {
  category: string;
  movements: string[];
}

export async function fetchMovementGroups(): Promise<MovementGroup[]> {
  return apiClient<MovementGroup[]>("/movement-groups");
}

export async function fetchInjuries(): Promise<string[]> {
  return apiClient<string[]>("/injuries");
}

// ==========================================
// Profile API
// ==========================================

export interface AppearanceInput {
  top?: string;
  bottom?: string;
  shoes?: string;
  hair?: string;
  build?: string;
  gear?: string[];
  notes?: string;
}

export interface ProfileResponse {
  id: number;
  name: string;
  birth_year: number;
  birth_month: number;
  birth_day: number;
  gender: string;
  height_cm: number;
  weight_kg: number;
  resting_hr_bpm?: number | null;
  sensor_calibration_version?: string | null;
  fitness_level: string;
  injuries: string[];
  appearance?: string | AppearanceInput;
  archived_at?: string;
}

export interface CreateProfileRequest {
  name?: string;
  birth_year?: number;
  birth_month?: number;
  birth_day?: number;
  gender?: string;
  height_cm?: number;
  weight_kg?: number;
  resting_hr_bpm?: number;
  fitness_level?: string;
  injuries?: string[];
  appearance?: string | AppearanceInput;
}

export interface UpdateProfileRequest {
  name?: string;
  birth_year?: number;
  birth_month?: number;
  birth_day?: number;
  gender?: string;
  height_cm?: number;
  weight_kg?: number;
  resting_hr_bpm?: number;
  clear_resting_hr?: boolean;
  fitness_level?: string;
  injuries?: string[];
  appearance?: string | AppearanceInput;
}

export async function createProfile(
  data: CreateProfileRequest,
): Promise<ProfileResponse> {
  return apiClient<ProfileResponse>("/profiles", {
    method: "POST",
    bodyPayload: data,
  });
}

export async function getProfile(id: number): Promise<ProfileResponse> {
  return apiClient<ProfileResponse>(`/profiles/${id}`);
}

export async function listProfiles(
  includeArchived = false,
): Promise<ProfileResponse[]> {
  const params = includeArchived ? "?include_archived=true" : "";
  return apiClient<ProfileResponse[]>(`/profiles${params}`);
}

export async function updateProfile(
  id: number,
  data: UpdateProfileRequest,
): Promise<ProfileResponse> {
  return apiClient<ProfileResponse>(`/profiles/${id}`, {
    method: "PUT",
    bodyPayload: data,
  });
}

export async function archiveProfile(id: number): Promise<void> {
  return apiClient(`/profiles/${id}/archive`, {
    method: "POST",
  });
}

export async function unarchiveProfile(id: number): Promise<void> {
  return apiClient(`/profiles/${id}/unarchive`, {
    method: "POST",
  });
}

export interface CreateSessionOptions {
  profileId: number;
  sessionId?: string;
  idempotencyKey: string;
  workoutType?: WorkoutType;
  movements?: string[];
  wodDescription?: string;
  signal?: AbortSignal;
  stepTimeoutMs?: number;
}

export interface CreateSessionResponse {
  session_id: string;
  status: string;
  workout_type: string;
}

/** Step 0: Register a workout session before uploading video or chunks */
export async function createSession(
  options: CreateSessionOptions,
): Promise<CreateSessionResponse> {
  const {
    profileId,
    sessionId,
    idempotencyKey,
    workoutType = "wod",
    movements = [],
    wodDescription,
    signal,
    stepTimeoutMs = 15000,
  } = options;
  const trimmedWod = wodDescription?.trim();
  const payload = {
    profile_id: profileId,
    idempotency_key: idempotencyKey,
    workout_type: workoutType,
    ...(sessionId ? { session_id: sessionId } : {}),
    ...(movements.length > 0 ? { movements } : {}),
    ...(trimmedWod ? { wod_description: trimmedWod } : {}),
  };

  const request = (requestSignal?: AbortSignal) =>
    apiClient<CreateSessionResponse>("/sessions", {
      method: "POST",
      bodyPayload: payload,
      signal: requestSignal,
    });

  const result = signal
    ? await request(signal)
    : await withStepTimeout(request, stepTimeoutMs, "createSession");

  if (!result?.session_id) {
    throw new Error("createSession did not return a session_id");
  }
  return result;
}

/** Step 1: Request a signed upload URL from our API */
export async function getUploadUrl(
  sessionId: string,
  filename: string,
  profileId: number,
  signal?: AbortSignal,
): Promise<UploadUrlResponse> {
  return apiClient<UploadUrlResponse>("/upload-url", {
    method: "POST",
    bodyPayload: { session_id: sessionId, filename, profile_id: profileId },
    signal,
  });
}

export interface PrepareSensorUploadRequest {
  calculation_version?: 1 | 2 | 3;
  profile_id: number;
  request_id: string;
  expected_version: string;
  size_bytes: number;
  sha256: string;
}

export interface PrepareSensorUploadResponse {
  request_id: string;
  version: string;
  state: string;
  object_name: string;
  upload_url?: string;
  required_headers?: Record<string, string>;
  expires_at?: string;
}

export interface CompleteSensorUploadRequest {
  profile_id: number;
  request_id: string;
  version: string;
}

export interface CompleteSensorUploadResponse {
  accepted: boolean;
  request_id?: string;
  version?: string;
  state: string;
  error_code?: string;
  retryable: boolean;
}

export interface SensorStatusResponse {
  request_id: string;
  version: string;
  state: string;
  last_error_code?: string | null;
  retryable: boolean;
}

export async function prepareSensorUpload(
  sessionId: string,
  req: PrepareSensorUploadRequest,
): Promise<PrepareSensorUploadResponse> {
  return apiClient<PrepareSensorUploadResponse>(
    `/sessions/${sessionId}/sensor-upload`,
    {
      method: "POST",
      bodyPayload: req,
    },
  );
}

export async function completeSensorUpload(
  sessionId: string,
  req: CompleteSensorUploadRequest,
): Promise<CompleteSensorUploadResponse> {
  return apiClient<CompleteSensorUploadResponse>(
    `/sessions/${sessionId}/sensor-complete`,
    {
      method: "POST",
      bodyPayload: req,
    },
  );
}

export async function getSensorStatus(
  sessionId: string,
  profileId: number,
): Promise<SensorStatusResponse> {
  const params = new URLSearchParams({ profile_id: String(profileId) });
  return apiClient<SensorStatusResponse>(
    `/sessions/${sessionId}/sensor-status?${params.toString()}`,
  );
}

export async function uploadSensorToGcs(
  uploadUrl: string,
  fileUri: string,
  requiredHeaders?: Record<string, string>,
): Promise<void> {
  return uploadSessionAssetToGcs(uploadUrl, fileUri, "application/x-ndjson", requiredHeaders);
}

/** Stream a session asset after checking the file, without constructing a background upload task. */
export async function uploadSessionAssetToGcs(
  uploadUrl: string,
  fileUri: string,
  mimeType: string,
  requiredHeaders?: Record<string, string>,
): Promise<void> {
  const info = await getInfoAsync(fileUri);
  if (!info.exists || info.isDirectory) {
    throw new Error("Session asset upload file is missing or is not a regular file");
  }

  const headers = {
    "Content-Type": mimeType,
    ...(requiredHeaders || {}),
  };

  // Unlike uploadTaskStartAsync, this native entry point checks file existence
  // before creating an iOS background task (which can throw an NSException).
  const response = await uploadAsync(
    uploadUrl,
    fileUri,
    {
      httpMethod: "PUT",
      headers,
      uploadType: FileSystemUploadType.BINARY_CONTENT,
    },
  );

  if (!response) {
    throw new Error(
      "Failed to upload session asset to GCS: No response from upload task.",
    );
  }

  if (response.status < 200 || response.status >= 300) {
    const err: any = new Error(
      `Failed to upload session asset to GCS: HTTP ${response.status} ${response.body || ""}`,
    );
    err.status = response.status;
    err.body = response.body;
    throw err;
  }
}

async function withStepTimeout<T>(
  fn: (signal: AbortSignal) => Promise<T>,
  timeoutMs: number,
  stepName: string,
): Promise<T> {
  const controller = new AbortController();
  let timer: ReturnType<typeof setTimeout> | undefined;
  const timeoutPromise = new Promise<never>((_, reject) => {
    timer = setTimeout(() => {
      try {
        controller.abort();
      } catch {}
      reject(new Error(`${stepName} timed out after ${timeoutMs}ms`));
    }, timeoutMs);
  });
  try {
    return await Promise.race([fn(controller.signal), timeoutPromise]);
  } finally {
    if (timer) clearTimeout(timer);
  }
}

/** Step 2: Stream the binary payload directly into GCS using Expo FileSystem */
export async function uploadToGcs(
  uploadUrl: string,
  fileUri: string,
  mimeType: string,
  onProgress?: (progress: number) => void,
  onCancelReady?: (cancel: () => Promise<void>) => void,
  timeoutMs?: number,
): Promise<void> {
  const info = await getInfoAsync(fileUri);
  if (!info.exists || info.isDirectory || info.size === 0) {
    throw new Error("Video upload file is missing, empty or is not a regular file");
  }
  const uploadTask = createUploadTask(
    uploadUrl,
    fileUri,
    {
      httpMethod: "PUT",
      headers: { "Content-Type": mimeType },
      uploadType: FileSystemUploadType.BINARY_CONTENT,
    },
    (data: UploadProgressData) => {
      if (onProgress && data.totalBytesExpectedToSend > 0) {
        onProgress(data.totalBytesSent / data.totalBytesExpectedToSend);
      }
    },
  );

  // Expose the cancel function to the caller before starting
  onCancelReady?.(() => uploadTask.cancelAsync());

  let timer: ReturnType<typeof setTimeout> | undefined;
  const uploadPromise = uploadTask.uploadAsync();
  const response = await (timeoutMs && timeoutMs > 0
    ? Promise.race([
        uploadPromise,
        new Promise<never>((_, reject) => {
          timer = setTimeout(() => {
            try {
              void uploadTask.cancelAsync?.();
            } catch {}
            reject(new Error(`GCS upload timed out after ${timeoutMs}ms`));
          }, timeoutMs);
        }),
      ]).finally(() => {
        if (timer) clearTimeout(timer);
      })
    : uploadPromise);

  if (!response) {
    throw new Error("Failed to upload to GCS: No response from upload task.");
  }

  if (response.status < 200 || response.status >= 300) {
    const err: any = new Error(
      `Failed to upload to GCS: HTTP ${response.status} ${response.body || ""}`,
    );
    err.status = response.status;
    err.body = response.body;
    throw err;
  }
}

export async function notifyUploadComplete(
  sessionId: string,
  gcsUri: string,
  movements: string[],
  injuries: string[],
  workoutType: string,
  profileId: number,
  appearanceHints?: string,
): Promise<UploadCompleteResponse> {
  return apiClient<UploadCompleteResponse>("/upload-complete", {
    method: "POST",
    bodyPayload: {
      session_id: sessionId,
      gcs_uri: gcsUri,
      movements,
      injuries,
      workout_type: workoutType,
      profile_id: profileId,
      ...(appearanceHints ? { appearance_hints: appearanceHints } : {}),
    },
  });
}

export async function notifyChunkUploadComplete(
  sessionId: string,
  gcsUri: string,
  movements: string[],
  injuries: string[],
  workoutType: string,
  profileId: number,
  startSecs: number | undefined,
  endSecs: number | undefined,
  heartRateBpm: number | undefined,
  workoutConfidence: number | undefined,
  appearanceHints: string | undefined,
  signal: AbortSignal | undefined,
  mediaChunk: RecordingMediaChunkIdentity,
): Promise<ChunkUploadCompleteResponse> {
  return apiClient<ChunkUploadCompleteResponse>("/chunk-complete", {
    method: "POST",
    signal,
    bodyPayload: {
      live_analysis_version: 1,
      media_pipeline_version: 1,
      client_chunk_id: mediaChunk.clientChunkId,
      capture_order: mediaChunk.captureOrder,
      session_id: sessionId,
      gcs_uri: gcsUri,
      movements,
      injuries,
      workout_type: workoutType,
      profile_id: profileId,
      ...(startSecs !== undefined ? { start_secs: startSecs } : {}),
      ...(endSecs !== undefined ? { end_secs: endSecs } : {}),
      ...(heartRateBpm !== undefined && heartRateBpm > 0
        ? { heart_rate_bpm: heartRateBpm }
        : {}),
      ...(workoutConfidence !== undefined
        ? { workout_confidence: workoutConfidence }
        : {}),
      ...(appearanceHints ? { appearance_hints: appearanceHints } : {}),
    },
  });
}

/**
 * Orchestrates the full 3-step workout upload flow.
 */
export async function processWorkoutVideo(
  fileUri: string,
  sessionId: string = "session_dev_001",
  options: ProcessWorkoutVideoOptions,
): Promise<UploadResult> {
  const {
    onProgress,
    onCancelReady,
    movements = [],
    injuries = [],
    mimeType = "video/mp4",
    workoutType = "wod",
    profileId,
  } = options;
  const filename = fileUri.split("/").pop() || "workout.mp4";

  if (!sessionId) {
    throw new Error(
      "session_id is required but was empty. The recording may not have started properly.",
    );
  }

  console.log(
    "🚀 Starting upload process for:",
    filename,
    "sessionId:",
    sessionId,
  );

  const { upload_url, gcs_uri } = await getUploadUrl(
    sessionId,
    filename,
    profileId,
  );
  console.log("✅ Got Signed URL");

  await uploadToGcs(upload_url, fileUri, mimeType, onProgress, onCancelReady);
  console.log("✅ Uploaded to GCS");

  const result = await notifyUploadComplete(
    sessionId,
    gcs_uri,
    movements,
    injuries,
    workoutType,
    profileId,
  );
  console.log("✅ Analysis Started:", result);

  return {
    taskId: result.task_id,
    sessionId: result.session_id,
  };
}

export async function processWorkoutChunk(
  fileUri: string,
  sessionId: string,
  options: ProcessWorkoutChunkOptions,
): Promise<ChunkUploadResult> {
  const {
    movements = [],
    injuries = [],
    mimeType = "video/mp4",
    workoutType = "wod",
    profileId,
    startSecs,
    endSecs,
    heartRateBpm,
    workoutConfidence,
    appearanceHints,
    maxRetries = 5,
    retryDelayMs = 5000,
    stepTimeoutMs = 15000,
    uploadTimeoutMs = 30000,
    onRetry,
    clientChunkId,
    captureOrder,
  } = options;
  const filename = fileUri.split("/").pop() || "chunk.mp4";
  if (!clientChunkId || typeof captureOrder !== "number" || !Number.isSafeInteger(captureOrder) || captureOrder <= 0) {
    throw new Error("A chunk upload requires a stable chunk ID and capture order");
  }
  const mediaChunk: RecordingMediaChunkIdentity = { clientChunkId, captureOrder };

  // DEBUG: Simulate slow upload. Set to 0 for normal behavior.
  // e.g. 15000 = each upload takes 15s extra, causing pile-up with 10s chunks.
  const DEBUG_SLOW_UPLOAD_MS = 0;
  if (DEBUG_SLOW_UPLOAD_MS > 0) {
    console.warn(
      `⏳ DEBUG: Simulating slow upload (${DEBUG_SLOW_UPLOAD_MS}ms delay)`,
    );
    await new Promise((resolve) => setTimeout(resolve, DEBUG_SLOW_UPLOAD_MS));
  }

  let lastError: unknown;
  // A completed PUT is immutable. Notification retries must keep the same object,
  // including when the server accepted the first notification but its reply was lost.
  let uploadedGcsUri: string | undefined;
  for (let attempt = 1; attempt <= maxRetries; attempt++) {
    try {
      if (!uploadedGcsUri) {
        const extension = filename.match(/\.(mp4|mov)$/i)?.[0] || ".mp4";
        const attemptFilename = `chunk_${mediaChunk.clientChunkId}_${ulid()}${extension}`;
        const { upload_url, gcs_uri } = await withStepTimeout(
          (signal) => getUploadUrl(sessionId, attemptFilename, profileId, signal),
          stepTimeoutMs,
          "getUploadUrl",
        );
        await uploadToGcs(
          upload_url,
          fileUri,
          mimeType,
          undefined,
          undefined,
          uploadTimeoutMs,
        );
        uploadedGcsUri = gcs_uri;
      }

      const result = await withStepTimeout(
        (signal) =>
          notifyChunkUploadComplete(
            sessionId,
            uploadedGcsUri!,
            movements,
            injuries,
            workoutType,
            profileId,
            startSecs,
            endSecs,
            heartRateBpm,
            workoutConfidence,
            appearanceHints,
            signal,
            mediaChunk,
          ),
        stepTimeoutMs,
        "notifyChunkUploadComplete",
      );

      if (!isPositiveDecimalString(result.chunk_id) ||
          !isPositiveDecimalString(result.source_generation) || !result.gcs_uri?.startsWith("gs://")) {
        throw new Error("Chunk approval did not include a valid source receipt");
      }

      return {
        taskId: result.task_id,
        sessionId: result.session_id,
        chunkId: result.chunk_id!,
        gcsUri: result.gcs_uri!,
        sourceGeneration: result.source_generation!,
      };
    } catch (error) {
      lastError = error;
      if (is4xxError(error)) {
        console.warn(
          `[processWorkoutChunk] 4xx client error on attempt ${attempt}; skipping retries:`,
          error,
        );
        throw error;
      }
      if (attempt < maxRetries) {
        onRetry?.(attempt, maxRetries, error);
        console.warn(
          `[processWorkoutChunk] Chunk upload failed (attempt ${attempt}/${maxRetries}). Retrying in ${retryDelayMs}ms...`,
          error,
        );
        await new Promise((resolve) => setTimeout(resolve, retryDelayMs));
      }
    }
  }

  throw lastError;
}

export interface MergeChunksResult {
  taskId: string;
  sessionId: string;
  message: string;
  mediaRunId?: string;
}

function isPositiveDecimalString(value: unknown): value is string {
  return typeof value === "string" && /^[1-9]\d*$/.test(value);
}

/**
 * Triggers server-side merging of all uploaded chunks for a session.
 * The backend downloads chunks from GCS, merges with FFmpeg, then
 * enqueues a full video analysis task on the merged video.
 */
export async function mergeChunks(
  sessionId: string,
  options: {
    workoutType?: WorkoutType;
    movements?: string[];
    injuries?: string[];
    profileId: number;
    enableTts?: boolean;
    wodDescription?: string;
    appearanceHints?: string;
    expectedChunkCount?: number;
    chunks?: RecordingMediaManifestChunk[];
    maxRetries?: number;
    retryDelayMs?: number;
  },
): Promise<MergeChunksResult> {
  const {
    workoutType = "wod",
    movements = [],
    injuries = [],
    profileId,
    enableTts = false,
    wodDescription,
    appearanceHints,
    expectedChunkCount,
    chunks,
    maxRetries = 3,
    retryDelayMs = 3000,
  } = options;

  const hasManifest = expectedChunkCount !== undefined || chunks !== undefined;
  if (hasManifest && (typeof expectedChunkCount !== "number" ||
      !Number.isSafeInteger(expectedChunkCount) || expectedChunkCount <= 0 || !chunks || chunks.length !== expectedChunkCount ||
      chunks.some((chunk) => !isPositiveDecimalString(chunk.chunk_id) ||
        !isPositiveDecimalString(chunk.source_generation)) ||
      new Set(chunks.map((chunk) => chunk.chunk_id)).size !== expectedChunkCount)) {
    throw new Error("A merge manifest requires one approved receipt for every captured chunk");
  }

  let lastError: unknown;
  for (let attempt = 1; attempt <= maxRetries; attempt++) {
    try {
      const result = await apiClient<{
        task_id: string;
        session_id: string;
        message: string;
        media_run_id?: string;
      }>("/merge-chunks", {
        method: "POST",
        bodyPayload: {
          session_id: sessionId,
          workout_type: workoutType,
          movements,
          injuries,
          profile_id: profileId,
          enable_tts: enableTts,
          ...(hasManifest ? {
            media_pipeline_version: 1,
            expected_chunk_count: expectedChunkCount,
            chunks,
          } : {}),
          ...(wodDescription ? { wod_description: wodDescription } : {}),
          ...(appearanceHints ? { appearance_hints: appearanceHints } : {}),
        },
      });

      return {
        taskId: result.task_id,
        sessionId: result.session_id,
        message: result.message,
        ...(result.media_run_id ? { mediaRunId: result.media_run_id } : {}),
      };
    } catch (error) {
      lastError = error;
      if (is4xxError(error)) {
        throw error;
      }
      if (attempt < maxRetries) {
        console.warn(
          `[mergeChunks] Failed (attempt ${attempt}/${maxRetries}). Retrying in ${retryDelayMs}ms...`,
          error,
        );
        await new Promise((resolve) => setTimeout(resolve, retryDelayMs));
      }
    }
  }

  throw lastError;
}

// ==========================================
// Video Download
// ==========================================

export interface VideoDownloadURLResponse {
  session_id: string;
  kind: string;
  download_url: string;
  filename: string;
  expires_at: string;
}

/**
 * Fetches a time-limited signed URL for downloading a session's video.
 * @param sessionId - The session ID
 * @param profileId - The profile ID (used for GCS path resolution)
 * @param kind - "merged" (video only) or "hardsubbed" (with guidance overlay)
 */
export async function fetchVideoDownloadURL(
  sessionId: string,
  profileId: number,
  kind: "merged" | "hardsubbed" | "encoded" = "merged",
): Promise<VideoDownloadURLResponse> {
  return apiClient<VideoDownloadURLResponse>(
    `/video-download/${sessionId}?kind=${kind}&profile_id=${profileId}`,
  );
}

// ==========================================
// Highlights
// ==========================================

import type { HighlightResult } from "./history";

export interface GenerateHighlightResult {
  task_id: string;
  session_id: string;
  message: string;
}

/**
 * Triggers server-side highlight video generation for a session.
 */
export async function generateHighlight(
  sessionId: string,
  profileId: number,
  maxDuration: number = 60,
  signal?: AbortSignal,
): Promise<GenerateHighlightResult> {
  return apiClient<GenerateHighlightResult>("/generate-highlight", {
    method: "POST",
    signal,
    bodyPayload: {
      session_id: sessionId,
      profile_id: profileId,
      max_duration: maxDuration,
    },
  });
}

/**
 * Fetches highlight results for a session. Returns all variants and their status.
 */
export async function fetchHighlightResults(
  sessionId: string,
  signal?: AbortSignal,
): Promise<HighlightResult[]> {
  return apiClient<HighlightResult[]>(`/highlight/${sessionId}`, { signal });
}

/**
 * Fetches a signed download URL for a specific highlight result.
 */
export async function fetchHighlightDownloadURL(
  highlightId: number,
): Promise<VideoDownloadURLResponse> {
  return apiClient<VideoDownloadURLResponse>(
    `/highlight-download/${highlightId}`,
  );
}

// ==========================================
// Retry Analysis
// ==========================================

export interface RetryAnalysisResponse {
  message: string;
  task_id: string;
  session_id: string;
}

/**
 * Re-triggers video analysis for a failed session using existing GCS files.
 */
export async function retryAnalysis(
  sessionId: string,
  profileId: number,
): Promise<RetryAnalysisResponse> {
  return apiClient<RetryAnalysisResponse>("/retry-analysis", {
    method: "POST",
    bodyPayload: {
      session_id: sessionId,
      profile_id: profileId,
    },
  });
}

// ==========================================
// Archive History
// ==========================================

/**
 * Archives a history record (soft-delete). The record won't appear in the history list.
 */
export async function archiveHistory(id: number): Promise<void> {
  return apiClient(`/history/${id}/archive`, {
    method: "POST",
  });
}

// ==========================================
// Generate Hardsubbed Video
// ==========================================

export interface GenerateHardSubResponse {
  message: string;
  task_id: string;
  session_id: string;
}

/**
 * Triggers generation of a hardsubbed video with burned-in subtitles.
 */
export async function generateHardSub(
  sessionId: string,
  profileId: number,
  enableTts: boolean = false,
): Promise<GenerateHardSubResponse> {
  return apiClient<GenerateHardSubResponse>("/generate-hardsub", {
    method: "POST",
    bodyPayload: {
      session_id: sessionId,
      profile_id: profileId,
      enable_tts: enableTts,
    },
  });
}

// ==========================================
// Parse Workout Image (Whiteboard OCR)
// ==========================================

export interface ParseWorkoutImageResponse {
  wod_description: string;
  movements: string[];
  raw_text: string;
}

/**
 * Sends a whiteboard photo to the backend for Gemini-based OCR + typo correction.
 * Returns structured WOD data including description, movements, and raw text.
 *
 * @param imageUri - Local file URI of the image (camera or gallery)
 */
export async function parseWorkoutImage(
  imageUri: string,
): Promise<ParseWorkoutImageResponse> {
  const url = `${API_BASE_URL}/parse-workout-image`;

  const filename = imageUri.split("/").pop() || "whiteboard.jpg";
  const ext = filename.split(".").pop()?.toLowerCase();
  const mimeType = ext === "png" ? "image/png" : "image/jpeg";

  const headers: Record<string, string> = {};
  const token = await getToken();
  if (token) {
    headers["Authorization"] = `Bearer ${token}`;
  }

  const response = await uploadAsync(url, imageUri, {
    httpMethod: "POST",
    uploadType: FileSystemUploadType.MULTIPART,
    fieldName: "image",
    mimeType,
    headers,
  });

  if (response.status === 401) {
    await notifyUnauthorized();
    throw new Error("Unauthorized");
  }

  if (response.status < 200 || response.status >= 300) {
    let errorMsg = `API Error [${response.status}]`;
    try {
      const parsed = JSON.parse(response.body);
      if (parsed.error) {
        errorMsg = parsed.error;
      }
    } catch {
      if (response.body) errorMsg += `: ${response.body}`;
    }
    throw new Error(errorMsg);
  }

  return JSON.parse(response.body) as ParseWorkoutImageResponse;
}

// ==========================================
// Parse Appearance Image
// ==========================================

/**
 * Sends a person photo to the backend for Gemini-based appearance parsing.
 * Returns structured appearance cues (persistent, session, removable).
 *
 * @param imageUri - Local file URI of the image (camera or gallery)
 */
export async function parseAppearanceImage(
  imageUri: string,
): Promise<{ appearance: string }> {
  const url = `${API_BASE_URL}/appearance-from-image`;

  const filename = imageUri.split("/").pop() || "person.jpg";
  const ext = filename.split(".").pop()?.toLowerCase();
  const mimeType = ext === "png" ? "image/png" : "image/jpeg";

  const headers: Record<string, string> = {};
  const token = await getToken();
  if (token) {
    headers["Authorization"] = `Bearer ${token}`;
  }

  const response = await uploadAsync(url, imageUri, {
    httpMethod: "POST",
    uploadType: FileSystemUploadType.MULTIPART,
    fieldName: "image",
    mimeType,
    headers,
  });

  if (response.status === 401) {
    await notifyUnauthorized();
    throw new Error("Unauthorized");
  }

  if (response.status < 200 || response.status >= 300) {
    let errorMsg = `API Error [${response.status}]`;
    try {
      const parsed = JSON.parse(response.body);
      if (parsed.error) {
        errorMsg = parsed.error;
      }
    } catch {
      if (response.body) errorMsg += `: ${response.body}`;
    }
    throw new Error(errorMsg);
  }

  return JSON.parse(response.body) as { appearance: string };
}

// ==========================================
// Debug Telemetry
// ==========================================

import type { TelemetrySession } from "../debug/types";

/**
 * Uploads a debug telemetry session JSON to the backend for GCS storage.
 * The backend writes it to gs://{bucket}/debug/telemetry/{profileId}/{sessionId}.json.
 */
export async function uploadDebugTelemetry(
  session: TelemetrySession,
): Promise<void> {
  await apiClient<{ ok: boolean }>("/debug/telemetry", {
    method: "POST",
    bodyPayload: session,
  });
}

// ==========================================
// Related WODs
// ==========================================

export type RelatedWODsResponse =
  components["schemas"]["controllers.RelatedWODsResponse"];

export interface FetchRelatedWodsParams {
  profileId: number;
  movement?: string;
  weightKg?: number;
  sessionId?: string;
  limit?: number;
}

export async function fetchRelatedWods(
  params: FetchRelatedWodsParams,
): Promise<RelatedWODsResponse> {
  const query = new URLSearchParams();
  query.append("profile_id", params.profileId.toString());
  if (params.movement) query.append("movement", params.movement);
  if (params.weightKg !== undefined && !isNaN(params.weightKg)) {
    query.append("weight_kg", params.weightKg.toString());
  }
  if (params.sessionId) query.append("session_id", params.sessionId);
  if (params.limit !== undefined)
    query.append("limit", params.limit.toString());

  return apiClient<RelatedWODsResponse>(`/related-wods?${query.toString()}`);
}

// ==========================================
// Pre-WOD Strategy & Scaling Advice
// ==========================================

export interface MuscleReadinessItem {
  group: string;
  name_ko: string;
  fatigue_score: number;
  state: "fresh" | "moderate" | "fatigued" | "exhausted";
  state_ko: string;
  note: string;
}

export interface TargetRPEInfo {
  score: number;
  label: string;
  pacing_strategy: string;
}

export interface ScalingAdviceItem {
  movement: string;
  recommendation: string;
  detail: string;
}

export interface MobilityWarmupItem {
  title: string;
  target_area: string;
  duration: string;
  reason: string;
}

export interface EvidenceCounts {
  total_sessions: number;
  valid_sessions: number;
  excluded_sessions: number;
  unresolved_time_sessions: number;
}

export interface HybridSensorBrief {
  heart_intensity?: number | null;
  motion_intensity?: number | null;
  hybrid_intensity: number;
  hybrid_load_au?: number | null;
  data_coverage: number;
  calibration_version?: string;
}

export interface RecentWorkoutSummary {
  session_id: string;
  workout_at: string;
  movements: string[];
  duration_seconds?: number | null;
  effort?: number | null;
  hybrid_sensor?: HybridSensorBrief | null;
  hybrid_sensor_excluded_reason?: "calibration_changed" | "calibration_provenance_unknown";
}

export interface EffortReflectionInfo {
  applied: boolean;
  rated_count: number;
  sensor_count: number;
  total_recent: number;
  reason?: string;
  recent_workouts?: RecentWorkoutSummary[];
}

export interface PreWodAdviceResponse {
  profile_id: number;
  history_revision?: string;
  overall_fatigue_score?: number | null;
  overall_state: string;
  overall_state_ko: string;
  muscle_readiness?: MuscleReadinessItem[];
  target_rpe?: TargetRPEInfo | null;
  effort_reflection?: EffortReflectionInfo | null;
  scaling_advice: ScalingAdviceItem[];
  mobility_warmup: MobilityWarmupItem[];
  overall_summary: string;
  advice_code?: string;
  evidence_status?: "no_history" | "insufficient" | "partial" | "complete" | string;
  evidence?: EvidenceCounts;
  as_of?: string;
  last_workout_at?: string | null;
}

export interface PreWodAdviceRequest {
  profile_id: number;
  wod_description?: string;
  movements?: string[];
}

export interface ProfileReadinessResponse {
  profile_id: number;
  history_revision?: string;
  overall_fatigue_score?: number | null;
  overall_state: string;
  overall_state_ko: string;
  muscle_readiness?: MuscleReadinessItem[];
  recent_workouts?: RecentWorkoutSummary[];
  evidence_status: "no_history" | "insufficient" | "partial" | "complete" | string;
  evidence: EvidenceCounts;
  as_of: string;
  last_workout_at?: string | null;
}

export async function fetchProfileReadiness(
  profileId: number,
  signal?: AbortSignal,
): Promise<ProfileReadinessResponse> {
  const params = new URLSearchParams({ profile_id: String(profileId) });
  return apiClient<ProfileReadinessResponse>(
    `/strategies/readiness?${params.toString()}`,
    { signal },
  );
}

export async function fetchPreWodAdvice(
  req: PreWodAdviceRequest,
): Promise<PreWodAdviceResponse> {
  return apiClient<PreWodAdviceResponse>("/strategies/pre-wod-advice", {
    method: "POST",
    bodyPayload: req,
  });
}

export function fetchActivitySummary(sessionId: string, profileId: number, signal?: AbortSignal): Promise<ActivitySummary> {
 return apiClient<ActivitySummary>(activitySummaryPath(sessionId, profileId), { signal });
}

export const getWODTraining = (sessionId: string) => apiClient<import("../../shared/wodTraining").WODTraining>(`/sessions/${sessionId}/wod-training`);
export const updateWODEffort = (sessionId: string, effort: number) => apiClient<import("../../shared/wodTraining").WODTraining>(`/sessions/${sessionId}/effort`, { method: "PUT", bodyPayload: { effort } });
export const getWODTrainingLoad = (profileId: number) => apiClient<import("../../shared/wodTraining").WODTrainingLoad>(`/wod-training-load?profile_id=${profileId}&timezone=${encodeURIComponent(Intl.DateTimeFormat().resolvedOptions().timeZone)}`);
