import { http, HttpResponse } from "msw";
import { setupServer } from "msw/node";
import {
  createSession,
  fetchMovements,
  fetchLegacyProcessingEnabled,
  fetchInjuries,
  getUploadUrl,
  uploadToGcs,
  uploadSensorToGcs,
  uploadSessionAssetToGcs,
  notifyUploadComplete,
  notifyChunkUploadComplete,
  processWorkoutVideo,
  processWorkoutChunk,
  is4xxError,
  isFeaturePaused,
  retryAnalysis,
  getErrorStatusCode,
  parseWorkoutImage,
  parseAppearanceImage,
  getWorkoutProgress,
  confirmPerformanceRecords,
  getPerformanceBenchmarks,
} from "./api";
import { FileSystemUploadType } from "expo-file-system/legacy";

// The createUploadTask mock needs to be defined here since jest-expo
// internally overrides __mocks__/expo-file-system/legacy.ts
export const mockUploadAsync = jest.fn().mockResolvedValue({
  status: 200,
  body: "",
  headers: {},
});
export const mockCreateUploadTask = jest.fn((url: string, fileUri: string, options?: any, callback?: any) => {
  return { uploadAsync: mockUploadAsync };
});
const mockSensorUploadAsync = jest.fn();

export const mockGetInfoAsync = jest.fn().mockResolvedValue({
  exists: true,
  size: 100,
});

jest.mock("expo-file-system/legacy", () => ({
  FileSystemUploadType: {
    BINARY_CONTENT: 0,
    MULTIPART: 1,
  },
  getInfoAsync: jest.fn().mockImplementation((path: string) => mockGetInfoAsync(path)),
  createUploadTask: jest.fn().mockImplementation((url: string, fileUri: string, options?: any, callback?: any) => mockCreateUploadTask(url, fileUri, options, callback)),
  uploadAsync: (...args: unknown[]) => mockSensorUploadAsync(...args),
}));

// We must require the module AFTER the mock is defined so that the tests
// can access the mocked exported function correctly.
const { createUploadTask } = require("expo-file-system/legacy");

const API_BASE_URL = "http://localhost:8088/api/v1";

const server = setupServer();

beforeAll(() => server.listen({ onUnhandledRequest: "error" }));
afterEach(() => {
  server.resetHandlers();
  jest.clearAllMocks();
});
afterAll(() => server.close());

describe("API Client Methods", () => {
  it.each([true, false])("reads direct upload availability from the authenticated API (%s)", async enabled => {
    server.use(http.get(`${API_BASE_URL}/processing-capabilities`, () =>
      HttpResponse.json({ legacy_processing_enabled: enabled }),
    ));
    await expect(fetchLegacyProcessingEnabled()).resolves.toBe(enabled);
  });

  it("distinguishes paused analysis retries from other 409 conflicts", async () => {
    server.use(http.post(`${API_BASE_URL}/retry-analysis`, () =>
      HttpResponse.json({ error_code: "FEATURE_PAUSED", error: "paused" }, { status: 409 }),
    ));
    const error = await retryAnalysis("legacy", 1).catch(error => error);
    expect(isFeaturePaused(error)).toBe(true);
    expect(isFeaturePaused({ status: 409, code: "SESSION_PROCESSING_CANCELLED" })).toBe(false);
  });

  describe("notifyChunkUploadComplete live observation contract", () => {
    it.each([
      { start: 0, end: 10, version: 1 },
      { start: 10.25, end: 20.75, version: 1 },
    ])("preserves live version and the capture interval %j", async ({ start, end, version }) => {
      let body: any;
      server.use(http.post(`${API_BASE_URL}/chunk-complete`, async ({ request }) => {
        body = await request.json();
        return HttpResponse.json({ task_id: "chunk-task", session_id: "warmup" });
      }));
      await notifyChunkUploadComplete(
        "warmup",
        "gs://bucket/chunk.mp4",
        [],
        [],
        "warmup",
        1,
        start,
        end,
        undefined,
        undefined,
        undefined,
        undefined,
        { clientChunkId: "01JQXYZ3K4M5N6P7Q8R9ABCDEF", captureOrder: 1 },
      );
      expect(body.live_analysis_version).toBe(version);
      expect(body.media_pipeline_version).toBe(1);
      expect(body.client_chunk_id).toBe("01JQXYZ3K4M5N6P7Q8R9ABCDEF");
      expect(body.capture_order).toBe(1);
      expect(body.workout_type).toBe("warmup");
      expect(body.start_secs).toBe(start);
      expect(body.end_secs).toBe(end);
    });
  });

  it.each([{ exists: false }, { exists: true, isDirectory: true }, { exists: true, size: 0 }])(
    "rejects an invalid video %j before constructing a native upload task", async (info) => {
      mockGetInfoAsync.mockResolvedValueOnce(info);
      await expect(uploadToGcs("https://gcs.fake/upload", "file:///missing.mp4", "video/mp4"))
        .rejects.toThrow("Video upload file is missing");
      expect(mockCreateUploadTask).not.toHaveBeenCalled();
    },
  );
  describe("uploadSensorToGcs", () => {
    beforeEach(() => {
      mockGetInfoAsync.mockResolvedValue({ exists: true, isDirectory: false });
      mockSensorUploadAsync.mockResolvedValue({ status: 200, body: "" });
    });

    it.each([
      { exists: false },
      { exists: true, isDirectory: true },
    ])("rejects invalid source %j before starting a native upload", async (info) => {
      mockGetInfoAsync.mockResolvedValueOnce(info);
      await expect(uploadSensorToGcs("https://gcs.fake/upload", "file:///missing.ndjson"))
        .rejects.toThrow("Session asset upload file is missing");
      expect(mockSensorUploadAsync).not.toHaveBeenCalled();
      expect(mockCreateUploadTask).not.toHaveBeenCalled();
    });

    it("uses the native upload entry point with a file-existence guard and preserves signed headers", async () => {
      await uploadSensorToGcs("https://gcs.fake/upload", "file:///sensor.ndjson", {
        "x-goog-if-generation-match": "0",
      });
      expect(mockSensorUploadAsync).toHaveBeenCalledWith(
        "https://gcs.fake/upload", "file:///sensor.ndjson", {
          httpMethod: "PUT",
          headers: { "Content-Type": "application/x-ndjson", "x-goog-if-generation-match": "0" },
          uploadType: FileSystemUploadType.BINARY_CONTENT,
        },
      );
      expect(mockCreateUploadTask).not.toHaveBeenCalled();
    });

    it("propagates a native rejection if the file disappears after preflight", async () => {
      mockSensorUploadAsync.mockRejectedValueOnce(new Error("File does not exist"));
      await expect(uploadSensorToGcs("https://gcs.fake/upload", "file:///sensor.ndjson"))
        .rejects.toThrow("File does not exist");
    });

    it("preserves HTTP errors for queue reconciliation", async () => {
      mockSensorUploadAsync.mockResolvedValueOnce({ status: 412, body: "Precondition Failed" });
      await expect(uploadSensorToGcs("https://gcs.fake/upload", "file:///sensor.ndjson"))
        .rejects.toMatchObject({ status: 412, body: "Precondition Failed" });
    });

    it.each(['image/jpeg', 'application/json'])("uploads Apple AI assets with %s content type", async mime => {
      await uploadSessionAssetToGcs('https://gcs.fake/upload', 'file:///evidence', mime);
      expect(mockSensorUploadAsync).toHaveBeenCalledWith('https://gcs.fake/upload', 'file:///evidence', {
        httpMethod: 'PUT', headers: { 'Content-Type': mime }, uploadType: FileSystemUploadType.BINARY_CONTENT,
      });
      expect(mockCreateUploadTask).not.toHaveBeenCalled();
    });
  });
  
  describe("fetchMovements", () => {
    it("should fetch movements successfully", async () => {
      server.use(
        http.get(`${API_BASE_URL}/movements`, ({ request }) => {
          expect(request.headers.get("X-API-Key")).toBeNull();
          return HttpResponse.json(["Squat", "Deadlift"]);
        })
      );
      
      const res = await fetchMovements();
      expect(res).toEqual(["Squat", "Deadlift"]);
    });

    it("should throw on server error", async () => {
      server.use(
        http.get(`${API_BASE_URL}/movements`, () => new HttpResponse(null, { status: 500 }))
      );
      await expect(fetchMovements()).rejects.toThrow(/API Error \[500\]/);
    });
  });

  describe("fetchInjuries", () => {
    it("should fetch injuries successfully", async () => {
      server.use(
        http.get(`${API_BASE_URL}/injuries`, () => HttpResponse.json(["Knee", "Shoulder"]))
      );
      const res = await fetchInjuries();
      expect(res).toEqual(["Knee", "Shoulder"]);
    });
  });

  describe("getUploadUrl", () => {
    it("should POST to /upload-url with correct payload", async () => {
      let capturedBody: any;
      server.use(
        http.post(`${API_BASE_URL}/upload-url`, async ({ request }) => {
          capturedBody = await request.json();
          return HttpResponse.json({
            upload_url: "https://gcs.fake/upload",
            gcs_uri: "gs://bucket/vid.mp4",
          });
        })
      );

      const res = await getUploadUrl("session_123", "test.mp4", 1);
      
      expect(capturedBody).toEqual({
        session_id: "session_123",
        filename: "test.mp4",
        profile_id: 1,
      });
      expect(res.upload_url).toBe("https://gcs.fake/upload");
      expect(res.gcs_uri).toBe("gs://bucket/vid.mp4");
    });
  });

  describe("uploadToGcs", () => {
    it("should create an upload task with correct arguments and call uploadAsync", async () => {
      // The `expo-file-system/legacy` module is mocked via `__mocks__` folder
      await uploadToGcs("https://gcs.fake/upload", "file:///fake/path.mp4", "video/mp4");

      expect(createUploadTask).toHaveBeenCalledTimes(1);
      expect(createUploadTask).toHaveBeenCalledWith(
        "https://gcs.fake/upload",
        "file:///fake/path.mp4",
        {
          httpMethod: "PUT",
          headers: { "Content-Type": "video/mp4" },
          uploadType: FileSystemUploadType.BINARY_CONTENT,
        },
        expect.any(Function)
      );
    });
  });

  describe("notifyUploadComplete", () => {
    it("should POST to /upload-complete with correct payload", async () => {
      let capturedBody: any;
      server.use(
        http.post(`${API_BASE_URL}/upload-complete`, async ({ request }) => {
          capturedBody = await request.json();
          return HttpResponse.json({
            task_id: "task_123",
            session_id: "session_123",
          });
        })
      );

      const res = await notifyUploadComplete(
        "session_123",
        "gs://bucket/vid.mp4",
        ["Squat"],
        ["Knee"],
        "wod",
        1
      );

      expect(capturedBody).toEqual({
        session_id: "session_123",
        gcs_uri: "gs://bucket/vid.mp4",
        movements: ["Squat"],
        injuries: ["Knee"],
        workout_type: "wod",
        profile_id: 1,
      });
      expect(res.task_id).toBe("task_123");
    });
  });

  describe("processWorkoutVideo (Orchestrator)", () => {
    it("should orchestrate the full 3-step upload flow", async () => {
      // 1. Mock Upload URL endpoint
      server.use(
        http.post(`${API_BASE_URL}/upload-url`, () => {
          return HttpResponse.json({
            upload_url: "https://gcs.fake/upload",
            gcs_uri: "gs://bucket/full-video.mp4",
          });
        })
      );

      // 2. Mock Complete endpoint
      server.use(
        http.post(`${API_BASE_URL}/upload-complete`, () => {
          return HttpResponse.json({
            task_id: "backend_task_999",
            session_id: "session_dev_001",
          });
        })
      );

      const onProgress = jest.fn();
      
      const result = await processWorkoutVideo("file:///test/video.mp4", "session_dev_001", {
        movements: ["Deadlift"],
        injuries: [],
        mimeType: "video/mp4",
        workoutType: "wod",
        profileId: 1,
        onProgress,
      });

      // Verify final return value
      expect(result.taskId).toBe("backend_task_999");
      expect(result.sessionId).toBe("session_dev_001");

      // Verify the Expo System upload task was dispatched
      expect(createUploadTask).toHaveBeenCalledTimes(1);
    });
  });

  describe("is4xxError and getErrorStatusCode", () => {
    it("identifies 4xx errors by status property", () => {
      const err400: any = new Error("Bad Request");
      err400.status = 400;
      expect(is4xxError(err400)).toBe(true);
      expect(getErrorStatusCode(err400)).toBe(400);

      const err422: any = new Error("Unprocessable");
      err422.status = 422;
      expect(is4xxError(err422)).toBe(true);
      expect(getErrorStatusCode(err422)).toBe(422);

      const err500: any = new Error("Server Error");
      err500.status = 500;
      expect(is4xxError(err500)).toBe(false);
      expect(getErrorStatusCode(err500)).toBe(500);

      const err408: any = new Error("Request Timeout");
      err408.status = 408;
      expect(is4xxError(err408)).toBe(false);
      expect(getErrorStatusCode(err408)).toBe(408);

      const err429: any = new Error("Too Many Requests");
      err429.status = 429;
      expect(is4xxError(err429)).toBe(false);
      expect(getErrorStatusCode(err429)).toBe(429);
    });

    it("identifies 4xx errors by error message pattern", () => {
      expect(is4xxError(new Error("API Error [400]: Bad Request"))).toBe(true);
      expect(getErrorStatusCode(new Error("API Error [400]: Bad Request"))).toBe(400);

      expect(is4xxError(new Error("Failed to upload to GCS: HTTP 403 Forbidden"))).toBe(true);
      expect(getErrorStatusCode(new Error("Failed to upload to GCS: HTTP 403 Forbidden"))).toBe(403);

      expect(is4xxError(new Error("API Error [408]: Request Timeout"))).toBe(false);
      expect(getErrorStatusCode(new Error("API Error [408]: Request Timeout"))).toBe(408);
      expect(is4xxError(new Error("API Error [429]: Too Many Requests"))).toBe(false);
      expect(getErrorStatusCode(new Error("API Error [429]: Too Many Requests"))).toBe(429);

      expect(is4xxError(new Error("API Error [502]: Bad Gateway"))).toBe(false);
      expect(is4xxError(new Error("Network request failed"))).toBe(false);
      expect(getErrorStatusCode(new Error("Network request failed"))).toBeNull();
    });
  });

  describe("processWorkoutChunk retry behavior", () => {
    const chunkOptions = {
      profileId: 1,
      clientChunkId: "01JQXYZ3K4M5N6P7Q8R9ABCDEF",
      captureOrder: 1,
      maxRetries: 5,
      retryDelayMs: 1, // minimal delay for test execution
    };

    beforeEach(() => {
      server.use(
        http.post(`${API_BASE_URL}/upload-url`, () => {
          return HttpResponse.json({
            upload_url: "https://gcs.fake/upload",
            gcs_uri: "gs://bucket/videos/1/test/chunk.mp4",
          });
        }),
        http.post(`${API_BASE_URL}/chunk-complete`, () => {
          return HttpResponse.json({
            task_id: "chunk_task_123",
            session_id: "session_chunk_001",
            chunk_id: "17",
            source_generation: "9007199254740993",
            gcs_uri: "gs://bucket/videos/1/test/chunk.mp4",
          });
        }),
      );
      mockUploadAsync.mockResolvedValue({ status: 200, body: "", headers: {} });
    });

    it("succeeds on first attempt without retrying", async () => {
      const onRetry = jest.fn();
      const res = await processWorkoutChunk("file:///chunk_0.mp4", "session_chunk_001", {
        ...chunkOptions,
        onRetry,
      });

      expect(res.taskId).toBe("chunk_task_123");
      expect(res.sessionId).toBe("session_chunk_001");
      expect(onRetry).not.toHaveBeenCalled();
    });

    it("retries a chunk notification against the completed upload and preserves the server receipt as strings", async () => {
      const approvals: any[] = [];
      let uploadUrls = 0;
      server.use(
        http.post(`${API_BASE_URL}/upload-url`, async ({ request }) => {
          uploadUrls++;
          const body = await request.json() as { filename: string };
          expect(body.filename).toMatch(/^chunk_01JQXYZ3K4M5N6P7Q8R9ABCDEF_[0-9A-HJKMNP-TV-Z]{26}\.mov$/);
          return HttpResponse.json({ upload_url: "https://gcs.fake/upload", gcs_uri: "gs://bucket/attempt.mov" });
        }),
        http.post(`${API_BASE_URL}/chunk-complete`, async ({ request }) => {
          approvals.push(await request.json());
          if (approvals.length === 1) return new HttpResponse(null, { status: 503 });
          return HttpResponse.json({ task_id: "chunk-v1", session_id: "session_chunk_001", chunk_id: "17",
            source_generation: "9007199254740993", gcs_uri: "gs://bucket/accepted.mov" });
        }),
      );
      const result = await processWorkoutChunk("file:///native.mov", "session_chunk_001", {
        ...chunkOptions, clientChunkId: "01JQXYZ3K4M5N6P7Q8R9ABCDEF", captureOrder: 2,
      });
      expect(uploadUrls).toBe(1);
      expect(mockCreateUploadTask).toHaveBeenCalledTimes(1);
      expect(approvals).toEqual([1, 2].map(() => expect.objectContaining({
        media_pipeline_version: 1, client_chunk_id: "01JQXYZ3K4M5N6P7Q8R9ABCDEF", capture_order: 2,
        gcs_uri: "gs://bucket/attempt.mov",
      })));
      expect(result).toEqual({ taskId: "chunk-v1", sessionId: "session_chunk_001", chunkId: "17",
        sourceGeneration: "9007199254740993", gcsUri: "gs://bucket/accepted.mov" });
    });

    it("uses a new object for each uncertain chunk upload while keeping the logical chunk ID", async () => {
      const filenames: string[] = [];
      let approval: any;
      mockUploadAsync.mockRejectedValueOnce(new Error("upload connection lost"));
      server.use(
        http.post(`${API_BASE_URL}/upload-url`, async ({ request }) => {
          const body = await request.json() as { filename: string };
          filenames.push(body.filename);
          return HttpResponse.json({ upload_url: "https://gcs.fake/upload", gcs_uri: `gs://bucket/${body.filename}` });
        }),
        http.post(`${API_BASE_URL}/chunk-complete`, async ({ request }) => {
          approval = await request.json();
          return HttpResponse.json({ task_id: "chunk-v1", session_id: "session_chunk_001", chunk_id: "18",
            source_generation: "1234", gcs_uri: approval.gcs_uri });
        }),
      );
      await processWorkoutChunk("file:///compressed.mp4", "session_chunk_001", {
        ...chunkOptions, clientChunkId: "01JQXYZ3K4M5N6P7Q8R9ABCDEF", captureOrder: 1,
      });
      expect(filenames).toHaveLength(2);
      expect(new Set(filenames).size).toBe(2);
      expect(approval.client_chunk_id).toBe("01JQXYZ3K4M5N6P7Q8R9ABCDEF");
      expect(approval.gcs_uri).toBe(`gs://bucket/${filenames[1]}`);
    });

    it("rejects a chunk response without a source receipt and never sends a legacy request", async () => {
      let body: any;
      server.use(http.post(`${API_BASE_URL}/chunk-complete`, async ({ request }) => {
        body = await request.json();
        return HttpResponse.json({ task_id: "old-server", session_id: "session_chunk_001" });
      }));
      await expect(processWorkoutChunk("file:///native.mp4", "session_chunk_001", {
        ...chunkOptions, maxRetries: 1,
        clientChunkId: "01JQXYZ3K4M5N6P7Q8R9ABCDEF", captureOrder: 1,
      })).rejects.toThrow("valid source receipt");
      expect(body.media_pipeline_version).toBe(1);
    });

    it("rejects missing or invalid chunk identity before making upload requests", async () => {
      const request = jest.fn();
      server.use(
        http.post(`${API_BASE_URL}/upload-url`, request),
        http.post(`${API_BASE_URL}/chunk-complete`, request),
      );
      await expect(processWorkoutChunk("file:///native.mp4", "session_chunk_001", {
        ...chunkOptions,
        clientChunkId: "",
        captureOrder: 1,
      })).rejects.toThrow("stable chunk ID and capture order");
      await expect(processWorkoutChunk("file:///native.mp4", "session_chunk_001", {
        ...chunkOptions,
        captureOrder: 0,
      })).rejects.toThrow("stable chunk ID and capture order");
      expect(request).not.toHaveBeenCalled();
    });

    it("retries on transient failure (e.g. 500) and succeeds on next attempt", async () => {
      let attempts = 0;
      server.use(
        http.post(`${API_BASE_URL}/upload-url`, () => {
          attempts++;
          if (attempts === 1) {
            return new HttpResponse(null, { status: 500, statusText: "Internal Error" });
          }
          return HttpResponse.json({
            upload_url: "https://gcs.fake/upload",
            gcs_uri: "gs://bucket/videos/1/test/chunk.mp4",
          });
        }),
      );

      const onRetry = jest.fn();
      const res = await processWorkoutChunk("file:///chunk_0.mp4", "session_chunk_001", {
        ...chunkOptions,
        onRetry,
      });

      expect(res.taskId).toBe("chunk_task_123");
      expect(onRetry).toHaveBeenCalledTimes(1);
      expect(onRetry).toHaveBeenCalledWith(1, 5, expect.any(Error));
      expect(attempts).toBe(2);
    });

    it("does NOT retry on 4xx error and throws immediately", async () => {
      let attempts = 0;
      server.use(
        http.post(`${API_BASE_URL}/upload-url`, () => {
          attempts++;
          return new HttpResponse(null, { status: 400, statusText: "Bad Request" });
        }),
      );

      const onRetry = jest.fn();
      await expect(
        processWorkoutChunk("file:///chunk_0.mp4", "session_chunk_001", {
          ...chunkOptions,
          onRetry,
        }),
      ).rejects.toThrow(/API Error \[400\]/);

      expect(attempts).toBe(1);
      expect(onRetry).not.toHaveBeenCalled();
    });

    it("exhausts maxRetries on continuous transient failures", async () => {
      server.use(
        http.post(`${API_BASE_URL}/upload-url`, () => {
          return new HttpResponse(null, { status: 503, statusText: "Service Unavailable" });
        }),
      );

      const onRetry = jest.fn();
      await expect(
        processWorkoutChunk("file:///chunk_0.mp4", "session_chunk_001", {
          ...chunkOptions,
          maxRetries: 3,
          retryDelayMs: 1,
          onRetry,
        }),
      ).rejects.toThrow(/API Error \[503\]/);

      expect(onRetry).toHaveBeenCalledTimes(2); // Retries after attempt 1 and attempt 2, fails on 3
    });

    it("cancels hung GCS upload when uploadTimeoutMs expires and retries", async () => {
      const mockCancelAsync = jest.fn().mockResolvedValue(undefined);
      mockCreateUploadTask.mockImplementationOnce(() => ({
        uploadAsync: jest.fn(() => new Promise(() => {})),
        cancelAsync: mockCancelAsync,
      }) as any);

      const onRetry = jest.fn();
      const res = await processWorkoutChunk("file:///chunk_0.mp4", "session_chunk_001", {
        ...chunkOptions,
        uploadTimeoutMs: 10,
        retryDelayMs: 1,
        onRetry,
      });

      expect(res.taskId).toBe("chunk_task_123");
      expect(mockCancelAsync).toHaveBeenCalledTimes(1);
      expect(onRetry).toHaveBeenCalledTimes(1);
    });

    it("times out hung getUploadUrl when stepTimeoutMs expires and retries", async () => {
      let urlAttempts = 0;
      server.use(
        http.post(`${API_BASE_URL}/upload-url`, async () => {
          urlAttempts++;
          if (urlAttempts === 1) {
            await new Promise((resolve) => setTimeout(resolve, 100));
          }
          return HttpResponse.json({
            upload_url: "https://gcs.fake/upload",
            gcs_uri: "gs://bucket/videos/1/test/chunk.mp4",
          });
        }),
      );

      const onRetry = jest.fn();
      const res = await processWorkoutChunk("file:///chunk_0.mp4", "session_chunk_001", {
        ...chunkOptions,
        stepTimeoutMs: 10,
        retryDelayMs: 1,
        onRetry,
      });

      expect(res.taskId).toBe("chunk_task_123");
      expect(onRetry).toHaveBeenCalledTimes(1);
      expect(urlAttempts).toBe(2);
    });
  });

  describe("mergeChunks retry behavior", () => {
    const { mergeChunks } = require("./api");

    it("sends the ordered receipt manifest without rounding source generations", async () => {
      let body: any;
      server.use(http.post(`${API_BASE_URL}/merge-chunks`, async ({ request }) => {
        body = await request.json();
        return HttpResponse.json({ task_id: "merge-v1", session_id: "session_merge_1", message: "Merge started", media_run_id: "19" });
      }));
      const chunks = [{ chunk_id: "17", source_generation: "9007199254740993" }, { chunk_id: "18", source_generation: "9007199254740995" }];
      const result = await mergeChunks("session_merge_1", {
        profileId: 1, expectedChunkCount: 2, chunks,
      });
      expect(body).toMatchObject({ media_pipeline_version: 1, expected_chunk_count: 2, chunks });
      expect(result.mediaRunId).toBe("19");
    });

    it("rejects incomplete, partial, or duplicate manifests before making a request", async () => {
      const request = jest.fn();
      server.use(http.post(`${API_BASE_URL}/merge-chunks`, request));
      await expect(mergeChunks("session_merge_1", {
        profileId: 1, expectedChunkCount: 2,
        chunks: [{ chunk_id: "17", source_generation: "10" }],
      })).rejects.toThrow("every captured chunk");
      await expect(mergeChunks("session_merge_1", {
        profileId: 1, expectedChunkCount: 2,
        chunks: [{ chunk_id: "17", source_generation: "10" }, { chunk_id: "17", source_generation: "10" }],
      })).rejects.toThrow("every captured chunk");
      await expect(mergeChunks("session_merge_1", {
        profileId: 1, expectedChunkCount: 2,
      })).rejects.toThrow("every captured chunk");
      await expect(mergeChunks("session_merge_1", {
        profileId: 1,
        chunks: [{ chunk_id: "17", source_generation: "10" }],
      })).rejects.toThrow("every captured chunk");
      expect(request).not.toHaveBeenCalled();
    });

    it("retries on transient 5xx failure and succeeds", async () => {
      let attempts = 0;
      server.use(
        http.post(`${API_BASE_URL}/merge-chunks`, () => {
          attempts++;
          if (attempts === 1) {
            return new HttpResponse(null, { status: 502, statusText: "Bad Gateway" });
          }
          return HttpResponse.json({
            task_id: "merge_task_1",
            session_id: "session_merge_1",
            message: "Merge started",
          });
        }),
      );

      const res = await mergeChunks("session_merge_1", {
        profileId: 1,
        maxRetries: 3,
        retryDelayMs: 1,
      });

      expect(res.taskId).toBe("merge_task_1");
      expect(attempts).toBe(2);
    });

    it("does NOT retry on 4xx error", async () => {
      let attempts = 0;
      server.use(
        http.post(`${API_BASE_URL}/merge-chunks`, () => {
          attempts++;
          return new HttpResponse(null, { status: 400, statusText: "Bad Request" });
        }),
      );

      await expect(
        mergeChunks("session_merge_1", {
          profileId: 1,
          maxRetries: 3,
          retryDelayMs: 1,
        }),
      ).rejects.toThrow(/API Error \[400\]/);
      expect(attempts).toBe(1);
    });
  });

  describe("parseWorkoutImage", () => {
    it("should upload image via uploadAsync with MULTIPART and return parsed workout", async () => {
      mockSensorUploadAsync.mockResolvedValueOnce({
        status: 200,
        body: JSON.stringify({
          wod_description: "Fran 21-15-9",
          movements: ["Thruster", "Pull-up"],
          raw_text: "FRAN 21-15-9",
        }),
      });

      const res = await parseWorkoutImage("file:///path/to/whiteboard.jpg");
      expect(res.wod_description).toBe("Fran 21-15-9");
      expect(res.movements).toEqual(["Thruster", "Pull-up"]);
      expect(res.raw_text).toBe("FRAN 21-15-9");
      expect(mockSensorUploadAsync).toHaveBeenCalledWith(
        expect.stringContaining("/parse-workout-image"),
        "file:///path/to/whiteboard.jpg",
        expect.objectContaining({
          httpMethod: "POST",
          uploadType: FileSystemUploadType.MULTIPART,
          fieldName: "image",
          mimeType: "image/jpeg",
        }),
      );
    });

    it("should handle png files with correct mimeType", async () => {
      mockSensorUploadAsync.mockResolvedValueOnce({
        status: 200,
        body: JSON.stringify({
          wod_description: "Grace",
          movements: ["Clean and Jerk"],
          raw_text: "GRACE",
        }),
      });

      await parseWorkoutImage("file:///path/to/board.png");
      expect(mockSensorUploadAsync).toHaveBeenCalledWith(
        expect.stringContaining("/parse-workout-image"),
        "file:///path/to/board.png",
        expect.objectContaining({
          mimeType: "image/png",
        }),
      );
    });

    it("should throw error with backend error message on non-200 response", async () => {
      mockSensorUploadAsync.mockResolvedValueOnce({
        status: 422,
        body: JSON.stringify({ error: "could not extract workout from image" }),
      });

      await expect(parseWorkoutImage("file:///path/to/whiteboard.jpg")).rejects.toThrow(
        "could not extract workout from image",
      );
    });

    it("should throw Unauthorized on 401 response", async () => {
      mockSensorUploadAsync.mockResolvedValueOnce({
        status: 401,
        body: "token expired",
      });

      await expect(parseWorkoutImage("file:///path/to/whiteboard.jpg")).rejects.toThrow(
        /^Unauthorized$/,
      );
    });
  });

  describe("parseAppearanceImage", () => {
    it("should upload image and return appearance string", async () => {
      mockSensorUploadAsync.mockResolvedValueOnce({
        status: 200,
        body: JSON.stringify({
          appearance: "Black shirt, grey shorts",
        }),
      });

      const res = await parseAppearanceImage("file:///path/to/person.jpg");
      expect(res.appearance).toBe("Black shirt, grey shorts");
      expect(mockSensorUploadAsync).toHaveBeenCalledWith(
        expect.stringContaining("/appearance-from-image"),
        "file:///path/to/person.jpg",
        expect.objectContaining({
          httpMethod: "POST",
          uploadType: FileSystemUploadType.MULTIPART,
          fieldName: "image",
          mimeType: "image/jpeg",
        }),
      );
    });

    it.each([
      { status: 300, body: "", message: "API Error [300]" },
      { status: 503, body: "Unavailable", message: "API Error [503]: Unavailable" },
      { status: 422, body: '{"error":"No person"}', message: "No person" },
    ])("preserves the upload error for status $status", async ({ status, body, message }) => {
      mockSensorUploadAsync.mockResolvedValueOnce({ status, body });
      await expect(parseAppearanceImage("file:///person.jpg")).rejects.toMatchObject({ message });
    });
  });
});

describe("performance evidence endpoints", () => {
  it("loads nullable progress without inventing evidence", async () => {
    server.use(http.get(`${API_BASE_URL}/sessions/new/workout-progress`, () => HttpResponse.json({ progress: null, records: [] })));
    await expect(getWorkoutProgress("new")).resolves.toEqual({ progress: null, records: [] });
  });
  it("sends current-source reviewed values and explicitly confirmed no external load", async () => {
    const body = { source_version: "evidence-a", records: [{ interval_id: "set-1", start_secs: 10, end_secs: 70, reps: 5, load: null, measurement: "window" as const, technique: "unspecified" as const }] };
    server.use(http.put(`${API_BASE_URL}/sessions/new/performance-records`, async ({ request }) => { expect(await request.json()).toEqual(body); return HttpResponse.json({ progress: null, records: [] }); }));
    await expect(confirmPerformanceRecords("new", body)).resolves.toEqual({ progress: null, records: [] });
  });
  it("preserves the 409 source conflict so the UI requires review", async () => {
    server.use(http.put(`${API_BASE_URL}/sessions/new/performance-records`, () => HttpResponse.json({ error: "source changed" }, { status: 409 })));
    await expect(confirmPerformanceRecords("new", { source_version: "old", records: [] })).rejects.toMatchObject({ status: 409 });
  });
  it("encodes the movement query and supplies the owned profile", async () => {
    server.use(http.get(`${API_BASE_URL}/performance-benchmarks`, ({ request }) => { const url = new URL(request.url); expect(url.searchParams.get("profile_id")).toBe("7"); expect(url.searchParams.get("movement")).toBe("Clean & Jerk"); return HttpResponse.json({ records: [], comparisons: [], best: [] }); }));
    await expect(getPerformanceBenchmarks(7, "Clean & Jerk")).resolves.toEqual({ records: [], comparisons: [], best: [] });
  });
});

describe("createSession", () => {
  it("POSTs to /sessions without session_id for server-generated creation and trims optional fields", async () => {
    let capturedBody: any;
    server.use(
      http.post(`${API_BASE_URL}/sessions`, async ({ request }) => {
        capturedBody = await request.json();
        return HttpResponse.json({
          session_id: "WOD-20261123-01ARZ3NDEKTSV4RRFFQ69G5FAV",
          status: "started",
          workout_type: "wod",
        });
      }),
    );

    const res = await createSession({
      profileId: 7,
      idempotencyKey: "upload-key-1",
      workoutType: "wod",
      wodDescription: "   ",
      movements: [],
    });

    expect(capturedBody).toEqual({
      profile_id: 7,
      idempotency_key: "upload-key-1",
      workout_type: "wod",
    });
    expect(capturedBody).not.toHaveProperty("session_id");
    expect(res).toEqual({
      session_id: "WOD-20261123-01ARZ3NDEKTSV4RRFFQ69G5FAV",
      status: "started",
      workout_type: "wod",
    });
  });

  it("includes explicit session_id, movements, and trimmed wod_description when provided", async () => {
    let capturedBody: any;
    server.use(
      http.post(`${API_BASE_URL}/sessions`, async ({ request }) => {
        capturedBody = await request.json();
        return HttpResponse.json({
          session_id: "WARMUP-20261123-01ARZ3NDEKTSV4RRFFQ69G5FAV",
          status: "started",
          workout_type: "warmup",
        });
      }),
    );

    await createSession({
      profileId: 3,
      sessionId: "WARMUP-20261123-01ARZ3NDEKTSV4RRFFQ69G5FAV",
      idempotencyKey: "rec-key-1",
      workoutType: "warmup",
      movements: ["Air Squat", "Push-up"],
      wodDescription: "  3 rounds mobility  ",
    });

    expect(capturedBody).toEqual({
      profile_id: 3,
      session_id: "WARMUP-20261123-01ARZ3NDEKTSV4RRFFQ69G5FAV",
      idempotency_key: "rec-key-1",
      workout_type: "warmup",
      movements: ["Air Squat", "Push-up"],
      wod_description: "3 rounds mobility",
    });
  });

  it("preserves HTTP status on 4xx rejection and validates session_id in response", async () => {
    server.use(
      http.post(`${API_BASE_URL}/sessions`, () =>
        HttpResponse.json({ error: "session conflict" }, { status: 409 }),
      ),
    );
    await expect(
      createSession({ profileId: 3, idempotencyKey: "conflict-key" }),
    ).rejects.toMatchObject({ status: 409 });

    server.use(
      http.post(`${API_BASE_URL}/sessions`, () =>
        HttpResponse.json({ status: "started", workout_type: "wod" }),
      ),
    );
    await expect(
      createSession({ profileId: 3, idempotencyKey: "missing-id-key" }),
    ).rejects.toThrow("createSession did not return a session_id");
  });
});
