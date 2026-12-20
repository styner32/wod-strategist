import { http, HttpResponse } from "msw";
import { setupServer } from "msw/node";
import { fetchAnalysisHistory, type AnalysisResult } from "./history";

// The module reads env vars at import time, so the base URL defaults to:
const API_BASE_URL = "http://localhost:8088/api/v1";

const mockData: AnalysisResult[] = [
  {
    id: 1,
    session_id: "WOD-2026-03-22-14-05",
    analysis_type: "wod",
    status: "completed",
    output: "Good form on squats. Watch your depth.",
    created_at: "2026-03-22T14:05:00Z",
    updated_at: "2026-03-22T14:10:00Z",
  },
  {
    id: 2,
    session_id: "WOD-2026-03-20-09-30",
    analysis_type: "wod",
    status: "completed",
    output: "Mobility improving steadily.",
    created_at: "2026-03-20T09:30:00Z",
    updated_at: "2026-03-20T09:35:00Z",
  },
];

// ---- MSW server setup ----
const server = setupServer();

beforeAll(() => server.listen({ onUnhandledRequest: "error" }));
afterEach(() => server.resetHandlers());
afterAll(() => server.close());

describe("fetchAnalysisHistory", () => {
  it("should send GET request to /history", async () => {
    let capturedMethod: string | undefined;
    let capturedAuth: string | null | undefined;

    server.use(
      http.get(`${API_BASE_URL}/history`, ({ request }) => {
        capturedMethod = request.method;
        capturedAuth = request.headers.get("Authorization");
        return HttpResponse.json(mockData);
      })
    );

    await fetchAnalysisHistory(1);

    expect(capturedMethod).toBe("GET");
    // No token in SecureStore during unit tests — Authorization is omitted
    expect(capturedAuth).toBeNull();
  });

  it("should send limit param when provided", async () => {
    let capturedUrl: string | undefined;

    server.use(
      http.get(`${API_BASE_URL}/history`, ({ request }) => {
        capturedUrl = request.url;
        return HttpResponse.json(mockData);
      })
    );

    await fetchAnalysisHistory(1, 100);

    expect(capturedUrl).toContain("profile_id=1");
    expect(capturedUrl).toContain("limit=100");
  });

  it("should send missing filter param only when provided", async () => {
    const capturedUrls: string[] = [];

    server.use(
      http.get(`${API_BASE_URL}/history`, ({ request }) => {
        capturedUrls.push(request.url);
        return HttpResponse.json(mockData);
      })
    );

    await fetchAnalysisHistory(1, undefined, "performance");
    await fetchAnalysisHistory(1);

    expect(capturedUrls[0]).toContain("profile_id=1");
    expect(capturedUrls[0]).toContain("missing=performance");
    expect(capturedUrls[1]).not.toContain("missing=");
  });

  it("should return the parsed JSON response body", async () => {
    server.use(
      http.get(`${API_BASE_URL}/history`, () => {
        return HttpResponse.json(mockData);
      })
    );

    const result = await fetchAnalysisHistory(1);

    expect(result).toHaveLength(2);
    expect(result[0]).toEqual(
      expect.objectContaining({
        id: 1,
        session_id: "WOD-2026-03-22-14-05",
        status: "completed",
      })
    );
    expect(result[1]).toEqual(
      expect.objectContaining({
        id: 2,
        session_id: "WOD-2026-03-20-09-30",
      })
    );
  });

  it("should throw when the server returns a non-OK status", async () => {
    server.use(
      http.get(`${API_BASE_URL}/history`, () => {
        return new HttpResponse("Service unavailable", { status: 503 });
      })
    );

    await expect(fetchAnalysisHistory(1)).rejects.toThrow(
      /API Error \[503\]/
    );
  });

  it("should throw when the server returns 404", async () => {
    server.use(
      http.get(`${API_BASE_URL}/history`, () => {
        return new HttpResponse("Not Found", { status: 404 });
      })
    );

    await expect(fetchAnalysisHistory(1)).rejects.toThrow(
      /API Error \[404\]/
    );
  });

  it("coalesces concurrent identical history requests and releases after completion", async () => {
    let requestCount = 0;
    server.use(
      http.get(`${API_BASE_URL}/history`, async () => {
        requestCount++;
        await new Promise((resolve) => setTimeout(resolve, 15));
        return HttpResponse.json(mockData);
      })
    );

    const [first, second, third] = await Promise.all([
      fetchAnalysisHistory(1),
      fetchAnalysisHistory(1),
      fetchAnalysisHistory(1),
    ]);
    expect(requestCount).toBe(1);
    expect(first).toHaveLength(2);
    expect(second).toEqual(first);
    expect(third).toEqual(first);

    await fetchAnalysisHistory(1);
    expect(requestCount).toBe(2);
  });
});
