jest.mock("react", () => jest.requireActual("../../node_modules/react"));

let mockInitialSearch = "";
const mockNavigate = jest.fn();
jest.mock("react-router-dom", () => {
  const React = require("react");
  return {
    Link: ({ to, children, ...props }: any) =>
      React.createElement("a", { href: to, ...props }, children),
    useSearchParams: () => {
      const [value, setValue] = React.useState(mockInitialSearch);
      return [
        new URLSearchParams(value),
        (next: URLSearchParams) => setValue(next.toString()),
      ];
    },
    useNavigate: () => mockNavigate,
  };
});

jest.mock("../src/auth/useAuth", () => ({
  useAuth: () => ({
    user: {
      username: "sunjin",
      profiles: [
        { id: 1, name: "Sunjin" },
        { id: 2, name: "Guest" },
      ],
    },
  }),
}));

jest.mock("../src/history/components/HeartRateSummaryPanel", () => ({
  HeartRateBadge: () => null,
}));

jest.mock("../src/api/history", () => ({
  historyApi: {
    list: jest.fn(),
    archive: jest.fn(),
    unarchive: jest.fn(),
    updateWODEffort: jest.fn(),
  },
}));

jest.mock("../src/api/stretches", () => ({
  ...jest.requireActual("../src/api/stretches"),
  stretchesApi: {
    list: jest.fn(),
  },
}));

jest.mock("../src/api/upload", () => ({
  validateFileSize: () => null,
  uploadApi: {
    createSession: jest.fn(),
    getUploadUrl: jest.fn(),
    completeUpload: jest.fn(),
  },
  uploadToGCS: jest.fn(),
}));

import { createElement } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { historyApi, type AnalysisResult } from "../src/api/history";
import { stretchesApi } from "../src/api/stretches";
import { SELECTED_PROFILE_STORAGE_KEY } from "../src/auth/selectedProfile";
import {
  historyLocation,
  historyScrollKey,
} from "../src/history/historyArchive";
import { HistoryListPage } from "../src/history/HistoryListPage";
import {
  formatDateGroupSummary,
  groupHistoryByDate,
} from "../src/history/sessionPresentation";
import { StretchesPage } from "../src/stretches/StretchesPage";
import { UploadPage } from "../src/upload/UploadPage";

const { act, create } = require("react-test-renderer");
const wait = () => new Promise((resolve) => setTimeout(resolve, 25));

function plainText(node: any): string {
  if (typeof node === "string" || typeof node === "number") return String(node);
  if (Array.isArray(node)) return node.map(plainText).join("");
  if (node && typeof node === "object" && "children" in node) {
    return plainText(node.children);
  }
  return "";
}

function makeMemoryStorage(initial?: Record<string, string>): {
  store: Map<string, string>;
  storage: Storage;
} {
  const store = new Map<string, string>(Object.entries(initial ?? {}));
  const storage: Storage = {
    get length() {
      return store.size;
    },
    clear: () => store.clear(),
    getItem: (key: string) => store.get(key) ?? null,
    key: (index: number) => Array.from(store.keys())[index] ?? null,
    removeItem: (key: string) => {
      store.delete(key);
    },
    setItem: (key: string, value: string) => {
      store.set(key, value);
    },
  };
  return { store, storage };
}

function makeSession(overrides: Partial<AnalysisResult> = {}): AnalysisResult {
  return {
    id: 1,
    profile_id: 1,
    session_id: "WOD-20261218-01MA3CR89XYZ012345",
    status: "COMPLETED",
    workout_type: "wod",
    wod_description: "AMRAP 15 · 월볼 15, 로잉 15칼로리",
    output: JSON.stringify({
      overall_summary: "후반에 월볼 세트가 더 자주 끊겼어요.",
      workout_type: "wod",
    }),
    session_score: JSON.stringify({
      evaluation_version: 1,
      overall: 78,
      intensity: 85,
      form: 67,
      consistency: 76,
    }),
    input_status: {
      effort_eligible: true,
      effort: 8,
      effort_missing: false,
      exercise_interval_count: 10,
      confirmed_interval_count: 10,
      needs_confirmation_count: 0,
      performance_missing: false,
    },
    created_at: "2026-12-18T10:30:00",
    updated_at: "2026-12-18T10:50:00",
    archived_at: null,
    ...overrides,
  };
}

describe("phase 3 list, stretches, and upload UX improvements", () => {
  const originalWindow = Object.getOwnPropertyDescriptor(globalThis, "window");
  const originalLocalStorage = Object.getOwnPropertyDescriptor(
    globalThis,
    "localStorage",
  );
  const originalSessionStorage = Object.getOwnPropertyDescriptor(
    globalThis,
    "sessionStorage",
  );
  let client: QueryClient;
  let tree: ReturnType<typeof create> | undefined;

  beforeEach(() => {
    jest.clearAllMocks();
    mockInitialSearch = "";
    tree = undefined;
    client = new QueryClient({
      defaultOptions: {
        queries: { retry: false, gcTime: Infinity },
        mutations: { retry: false, gcTime: Infinity },
      },
    });
    delete (globalThis as { IntersectionObserver?: unknown }).IntersectionObserver;
    const { storage: local } = makeMemoryStorage();
    const { storage: session } = makeMemoryStorage();
    Object.defineProperty(globalThis, "localStorage", {
      configurable: true,
      writable: true,
      value: local,
    });
    Object.defineProperty(globalThis, "sessionStorage", {
      configurable: true,
      writable: true,
      value: session,
    });
    Object.defineProperty(globalThis, "window", {
      configurable: true,
      writable: true,
      value: {
        scrollY: 0,
        scrollTo: jest.fn(),
        confirm: jest.fn(() => true),
        sessionStorage: session,
        localStorage: local,
      },
    });
    (historyApi.list as jest.Mock).mockResolvedValue([]);
    (stretchesApi.list as jest.Mock).mockResolvedValue([]);
  });

  afterEach(async () => {
    if (tree) {
      await act(async () => tree?.unmount());
      tree = undefined;
    }
    client.clear();
    if (originalWindow) {
      Object.defineProperty(globalThis, "window", originalWindow);
    } else {
      delete (globalThis as { window?: unknown }).window;
    }
    if (originalLocalStorage) {
      Object.defineProperty(globalThis, "localStorage", originalLocalStorage);
    } else {
      delete (globalThis as { localStorage?: unknown }).localStorage;
    }
    if (originalSessionStorage) {
      Object.defineProperty(globalThis, "sessionStorage", originalSessionStorage);
    } else {
      delete (globalThis as { sessionStorage?: unknown }).sessionStorage;
    }
  });

  it("preserves missing filters in historyLocation and groups sessions by date in input order", () => {
    expect(historyLocation(2, true, "performance")).toBe(
      "/?profile_id=2&archived=true",
    );
    expect(historyLocation(1, false, "effort")).toBe(
      "/?profile_id=1&missing=effort",
    );
    expect(historyLocation(1, false, "unknown")).toBe("/?profile_id=1");

    const now = new Date(2026, 11, 20, 12, 0, 0);
    const groups = groupHistoryByDate(
      [
        makeSession({
          id: 1,
          session_id: "WOD-20261218-01AAA",
          workout_type: "wod",
          created_at: "2026-12-18T11:00:00",
        }),
        makeSession({
          id: 2,
          session_id: "WARMUP-20261218-01BBB",
          workout_type: "warmup",
          created_at: "2026-12-18T10:00:00",
        }),
        makeSession({
          id: 3,
          session_id: "WARMUP-20261218-01CCC",
          workout_type: "warmup",
          created_at: "2026-12-18T09:40:00",
        }),
        makeSession({
          id: 4,
          session_id: "WOD-20251217-01DDD",
          workout_type: "wod",
          created_at: "2025-12-17T08:00:00",
        }),
      ],
      now,
    );

    expect(groups).toHaveLength(2);
    expect(groups[0].key).toBe("2026-12-18");
    expect(groups[0].label).toMatch(/^12월 18일 \(/);
    expect(formatDateGroupSummary(groups[0].counts)).toBe(
      "본운동 1건 · 준비운동 2건",
    );
    expect(groups[1].key).toBe("2025-12-17");
    expect(groups[1].label).toMatch(/^2025년 12월 17일 \(/);
  });

  it("renders human-readable date-grouped HistoryListPage cards, preserves missing filter, and restores scroll", async () => {
    mockInitialSearch = "profile_id=1&missing=performance";
    const scrollKey = historyScrollKey(1, false, "performance");
    window.sessionStorage.setItem(scrollKey, "460");

    const mainRow = makeSession({
      id: 11,
      session_id: "WOD-20261218-01MA3CR89XYZ012345",
      wod_description: "월볼 · 로잉",
      created_at: "2026-12-18T11:30:00",
      input_status: {
        effort_eligible: true,
        effort: null,
        effort_missing: false,
        exercise_interval_count: 13,
        confirmed_interval_count: 4,
        needs_confirmation_count: 2,
        performance_missing: true,
      },
    });
    const warmupRow = makeSession({
      id: 12,
      session_id: "WARMUP-20261218-01WARMUP00000001",
      workout_type: "warmup",
      wod_description: "",
      created_at: "2026-12-18T11:00:00",
      input_status: {
        effort_eligible: false,
        effort: null,
        effort_missing: false,
        exercise_interval_count: 3,
        confirmed_interval_count: 3,
        needs_confirmation_count: 0,
        performance_missing: false,
      },
    });
    (historyApi.list as jest.Mock).mockResolvedValue([mainRow, warmupRow]);

    await act(async () => {
      tree = create(
        createElement(QueryClientProvider, { client }, createElement(HistoryListPage)),
      );
    });
    await act(async () => {
      await wait();
    });

    const text = plainText(tree!.toJSON());
    expect(text).toContain("운동 기록");
    expect(text).toContain("월볼 · 로잉");
    expect(text).toContain("준비운동");
    expect(text).toContain("본운동 1건 · 준비운동 1건");
    expect(text).toContain("AI 평가 78점");
    expect(text).not.toContain("WOD-20261218-01MA3CR");
    expect(text).not.toContain("총 사용 토큰");
    expect(text).toContain("더보기에서 확인할 수 있습니다");

    const anchors = tree!.root.findAllByType("a");
    expect(anchors[0].props.href).toBe(
      `/sessions/${encodeURIComponent(mainRow.session_id)}?profile_id=1&missing=performance`,
    );
    expect(anchors.map((a: any) => a.props.href)).toContain(
      `/sessions/${encodeURIComponent(mainRow.session_id)}?profile_id=1&missing=performance&tab=performance`,
    );
    expect(anchors[anchors.length - 1].props.href).toBe("/more");

    expect(window.scrollTo).toHaveBeenCalledWith({ top: 460, behavior: "auto" });
    expect(window.sessionStorage.getItem(scrollKey)).toBeNull();

    // Clicking a card saves current scrollY for the active filter key
    (window as any).scrollY = 320;
    await act(async () => {
      anchors[0].props.onClick?.();
    });
    expect(window.sessionStorage.getItem(scrollKey)).toBe("320");
  });

  it("shows 3-step Korean onboarding in active HistoryListPage empty state", async () => {
    (historyApi.list as jest.Mock).mockResolvedValue([]);

    await act(async () => {
      tree = create(
        createElement(QueryClientProvider, { client }, createElement(HistoryListPage)),
      );
    });
    await act(async () => {
      await wait();
    });

    const text = plainText(tree!.toJSON());
    expect(text).toContain("아직 기록된 운동이 없습니다");
    expect(text).toContain("1. 운동 영상 업로드");
    expect(text).toContain("2. 수행 구간 확정");
    expect(text).toContain("3. 코칭·스트레칭 확인");
    expect(tree!.root.findAllByType("a").map((a: any) => a.props.href)).toContain(
      "/upload",
    );
  });

  it("separates personalized stretches from catalog, uses 16px search, and expands long rationale", async () => {
    const longReason =
      "월볼 스쿼트 후반부에서 발목 배측굴곡 가동성 저하와 힙 힌지 피로가 함께 관찰되었습니다. 딥 스쿼트 하단에서 발뒤꿈치가 살짝 들리는 경향이 보여 다음 세션 전 종아리와 발목 앞쪽 긴장을 충분히 풀어주고 가동 범위를 확보하는 루틴을 권장합니다.";
    (stretchesApi.list as jest.Mock).mockResolvedValue([
      {
        id: 1,
        name: "Ankle Dorsiflexion Rock",
        target_area: "Legs & Ankles",
        description: "Keep heel flat on the ground and drive knee over toes.",
        duration_hint: "60s each side",
        aliases: [],
        created_at: "2026-01-01T00:00:00Z",
        updated_at: "2026-01-01T00:00:00Z",
      },
      {
        id: 2,
        name: "Thread the Needle",
        target_area: "Spine & Back",
        description: "Rotate thoracic spine gently on exhale.",
        duration_hint: "45s each side",
        aliases: [],
        created_at: "2026-01-01T00:00:00Z",
        updated_at: "2026-01-01T00:00:00Z",
      },
    ]);
    (historyApi.list as jest.Mock).mockResolvedValue([
      makeSession({
        id: 21,
        stretch_recommendations: JSON.stringify([
          {
            stretch: "Ankle Dorsiflexion Rock",
            target_area: "Legs & Ankles",
            reason: longReason,
            duration_hint: "양측 각 60초",
          },
        ]),
      }),
    ]);

    await act(async () => {
      tree = create(
        createElement(QueryClientProvider, { client }, createElement(StretchesPage)),
      );
    });
    await act(async () => {
      await wait();
    });

    const rootText = plainText(tree!.toJSON());
    expect(rootText).toContain("맞춤 스트레칭");
    expect(rootText).toContain("내 운동 분석 기반 추천 (1)");
    expect(rootText).toContain("기본 모빌리티 카탈로그 전체 보기 (2)");
    expect(rootText).toContain("동작 설명 보기");

    // 16px search input prevents iOS Safari zoom
    const searchInput = tree!.root
      .findAllByType("input")
      .find((input: any) => input.props.placeholder?.includes("스트레칭"));
    expect(searchInput?.props.className).toContain("text-base");

    // Long rationale starts clamped with "더보기" toggle and expands to "접기"
    const toggleBtn = tree!.root
      .findAllByType("button")
      .find((btn: any) => plainText(btn) === "더보기");
    expect(toggleBtn).toBeDefined();
    await act(async () => {
      toggleBtn!.props.onClick();
    });
    const collapseBtn = tree!.root
      .findAllByType("button")
      .find((btn: any) => plainText(btn) === "접기");
    expect(collapseBtn).toBeDefined();

    // Category filter in Korean filters AI section & catalog section cleanly
    const chestBtn = tree!.root
      .findAllByType("button")
      .find((btn: any) => plainText(btn) === "가슴·어깨");
    await act(async () => {
      chestBtn!.props.onClick();
    });
    expect(plainText(tree!.toJSON())).toContain("내 운동 분석 기반 추천 (0)");
  });

  it("localizes UploadPage, provides 16px controls and collapsible optional metadata, and inherits selected profile", async () => {
    window.localStorage.setItem(SELECTED_PROFILE_STORAGE_KEY, "2");

    await act(async () => {
      tree = create(createElement(UploadPage));
    });

    const text = plainText(tree!.toJSON());
    expect(text).toContain("운동 영상 업로드");
    expect(text).toContain("탭해서 운동 영상 선택");
    expect(text).toContain("선택 입력 · WOD 설명 및 복장 힌트");
    expect(text).toContain("업로드 및 분석 시작");

    const profileSelect = tree!.root.findByProps({ id: "upload-profile" });
    expect(profileSelect.props.value).toBe(2);
    expect(profileSelect.props.className).toContain("text-base");

    const wodInput = tree!.root.findByProps({ id: "upload-wod-description" });
    const appearanceInput = tree!.root.findByProps({ id: "upload-target-appearance" });
    expect(wodInput.props.className).toContain("text-base");
    expect(appearanceInput.props.className).toContain("text-base");
  });
});
