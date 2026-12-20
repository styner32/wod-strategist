jest.mock("react", () => jest.requireActual("../../node_modules/react"));
jest.mock("react-router-dom", () => {
  const React = require("react");
  return {
    Link: ({ to, children, ...props }: any) =>
      React.createElement("a", { href: to, ...props }, children),
  };
});
const mockLogout = jest.fn();
jest.mock("../src/auth/useAuth", () => ({
  useAuth: () => ({
    user: {
      username: "sunjin",
      profiles: [
        { id: 1, name: "Sunjin", fitness_level: "rx" },
        { id: 2, name: "Guest", fitness_level: "scaled" },
      ],
    },
    logout: mockLogout,
  }),
}));
jest.mock("../src/api/history", () => ({
  historyApi: {
    getTotalCost: jest.fn(),
  },
}));

import { createElement } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { api, ApiError } from "../src/api/client";
import {
  readSelectedProfileId,
  resolveSelectedProfileId,
  SELECTED_PROFILE_STORAGE_KEY,
  writeSelectedProfileId,
} from "../src/auth/selectedProfile";
import { historyApi } from "../src/api/history";
import { MorePage } from "../src/more/MorePage";

const { act, create } = require("react-test-renderer");

describe("phase 1 navigation, auth 401 handling, and shared profile preference", () => {
  const originalFetch = Object.getOwnPropertyDescriptor(globalThis, "fetch");
  const originalWindow = Object.getOwnPropertyDescriptor(globalThis, "window");
  const originalLocalStorage = Object.getOwnPropertyDescriptor(
    globalThis,
    "localStorage",
  );

  function installStorage(initial?: Record<string, string>) {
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
    Object.defineProperty(globalThis, "localStorage", {
      configurable: true,
      writable: true,
      value: storage,
    });
    return { store, storage };
  }

  afterEach(() => {
    jest.clearAllMocks();
    if (originalFetch) {
      Object.defineProperty(globalThis, "fetch", originalFetch);
    } else {
      delete (globalThis as { fetch?: unknown }).fetch;
    }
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
  });

  it("resolves and persists selected profile across pages", () => {
    const store = new Map<string, string>();
    const storage = {
      getItem: (key: string) => store.get(key) ?? null,
      setItem: (key: string, value: string) => void store.set(key, value),
      removeItem: (key: string) => void store.delete(key),
    };
    const profiles = [{ id: 10 }, { id: 20 }];

    expect(readSelectedProfileId(storage)).toBeNull();
    expect(resolveSelectedProfileId(profiles, null, storage)).toBe(10);

    writeSelectedProfileId(20, storage);
    expect(store.get(SELECTED_PROFILE_STORAGE_KEY)).toBe("20");
    expect(readSelectedProfileId(storage)).toBe(20);
    expect(resolveSelectedProfileId(profiles, null, storage)).toBe(20);

    // Explicit profile overrides stored preference
    expect(resolveSelectedProfileId(profiles, 10, storage)).toBe(10);

    // Non-existent stored ID falls back to first profile
    writeSelectedProfileId(999, storage);
    expect(resolveSelectedProfileId(profiles, null, storage)).toBe(10);

    writeSelectedProfileId(null, storage);
    expect(readSelectedProfileId(storage)).toBeNull();
  });

  it("does not reload /login on failed login 401 and redirects on other 401 responses", async () => {
    const locationMock = { pathname: "/login", href: "https://formbuddy.fit/login" };
    Object.defineProperty(globalThis, "window", {
      configurable: true,
      writable: true,
      value: { location: locationMock },
    });

    const fetchMock = jest.fn().mockResolvedValue({
      ok: false,
      status: 401,
      json: async () => ({ error: "Invalid username or password" }),
    });
    Object.defineProperty(globalThis, "fetch", {
      configurable: true,
      writable: true,
      value: fetchMock,
    });

    await expect(
      api.post("/auth/web/login", { username: "a", password: "b" }),
    ).rejects.toMatchObject({
      name: "ApiError",
      status: 401,
      message: "Invalid username or password",
    });
    expect(locationMock.href).toBe("https://formbuddy.fit/login");

    // On protected endpoints outside /login, 401 still redirects to /login
    locationMock.pathname = "/";
    await expect(api.get("/history")).rejects.toBeInstanceOf(ApiError);
    expect(locationMock.href).toBe("/login");
  });

  it("renders MorePage with archive link, catalog link, AI cost summary, profile switch, and logout", async () => {
    const { store } = installStorage({ [SELECTED_PROFILE_STORAGE_KEY]: "2" });
    (historyApi.getTotalCost as jest.Mock).mockResolvedValue({
      cost_usd: 1.234,
      cost_krw: 1700,
      total_tokens: 12345,
      prompt_tokens: 10000,
      candidate_tokens: 2345,
    });

    const client = new QueryClient({
      defaultOptions: { queries: { retry: false, gcTime: Infinity } },
    });

    let tree: ReturnType<typeof create>;
    await act(async () => {
      tree = create(
        createElement(
          QueryClientProvider,
          { client },
          createElement(MorePage),
        ),
      );
    });
    await act(async () => {
      await new Promise((resolve) => setTimeout(resolve, 20));
    });

    expect(historyApi.getTotalCost).toHaveBeenCalledWith(2);

    const links = tree!.root.findAllByType("a").map((a: any) => a.props.href);
    expect(links).toContain("/?profile_id=2&archived=true");
    expect(links).toContain("/stretches/manage");

    const select = tree!.root.findByType("select");
    expect(select.props.value).toBe(2);
    await act(async () => select.props.onChange({ target: { value: "1" } }));
    expect(store.get(SELECTED_PROFILE_STORAGE_KEY)).toBe("1");

    const logoutBtn = tree!.root
      .findAllByType("button")
      .find((b: any) => b.children.includes("로그아웃"));
    expect(logoutBtn).toBeDefined();
    await act(async () => logoutBtn.props.onClick());
    expect(mockLogout).toHaveBeenCalledTimes(1);

    await act(async () => tree!.unmount());
    client.clear();
  });
});
