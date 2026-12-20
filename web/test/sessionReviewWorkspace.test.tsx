jest.mock("react", () => jest.requireActual("../../node_modules/react"));
let mockLastRemarkPlugins: unknown;
jest.mock("react-markdown", () => {
  const React = require("react");
  return ({ children, components, remarkPlugins }: any) => {
    mockLastRemarkPlugins = remarkPlugins;
    const P = components?.p ?? "p";
    return React.createElement(P, null, children);
  };
});
jest.mock("remark-gfm", () => () => {});
jest.mock("../src/history/components/analysisMarkdown.css", () => ({}));

import { createElement, useEffect, useState } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { ChunkInspector } from "../src/history/components/ChunkInspector";
import {
  SessionReviewWorkspace,
  type ReviewPlayerState,
} from "../src/history/components/SessionReviewWorkspace";
import { TrackingBoxOverlay } from "../src/history/components/TrackingBoxOverlay";
import { VideoTransportBar, clampSeekTime, formatPreciseTime } from "../src/history/components/VideoTransportBar";
import { AnalysisMarkdown } from "../src/history/components/AnalysisMarkdown";
import {
  MINI_PLAYER_STORAGE_KEY,
  readMiniPlayerPreference,
  writeMiniPlayerPreference,
} from "../src/history/miniPlayer";

const { act, create } = require("react-test-renderer");

it("keeps the player and edited performance record mounted when changing panels", async () => {
  const mounted = jest.fn(), unmounted = jest.fn();
  function Player() {
    useEffect(() => { mounted(); return unmounted; }, []);
    return createElement("video", { src: "original.mp4" });
  }
  function Editor() {
    const [value, setValue] = useState("5");
    return createElement("input", { value, onChange: (event: { target: { value: string } }) => setValue(event.target.value) });
  }
  let tree: ReturnType<typeof create>;
  await act(async () => {
    tree = create(createElement(SessionReviewWorkspace, {
      player: createElement(Player),
      panels: [
        { id: "summary", label: "영상 요약", content: createElement("p", {}, "요약") },
        { id: "performance", label: "수행 이력", content: createElement(Editor) },
      ],
    }));
  });
  const tab = (index: number) => tree.root.findAllByProps({ role: "tab" })[index];
  await act(async () => tab(1).props.onClick());
  await act(async () => tree.root.findByType("input").props.onChange({ target: { value: "58" } }));
  await act(async () => tab(0).props.onClick());
  await act(async () => tab(1).props.onClick());
  expect(tree.root.findByType("input").props.value).toBe("58");
  expect(tree.root.findAllByType("video")).toHaveLength(1);
  expect(mounted).toHaveBeenCalledTimes(1);
  expect(unmounted).not.toHaveBeenCalled();
  const panels = tree.root.findAllByProps({ role: "tabpanel" });
  expect(panels.map((panel: { props: { hidden: boolean } }) => panel.props.hidden)).toEqual([true, false]);
  // Scroll container must establish a containing block so sr-only inputs inside panels cannot escape to lg:sticky
  expect(panels[0].parent?.props.className.split(/\s+/)).toContain("relative");
  expect(panels[0].parent?.props.className).toContain("lg:overflow-y-auto");
  await act(async () => tree.unmount());
});

it("supports keyboard navigation with a single tab stop and matching panel labels", async () => {
  const focus = jest.fn();
  let tree: ReturnType<typeof create>;
  await act(async () => {
    tree = create(createElement(SessionReviewWorkspace, {
      player: createElement("video"),
      panels: ["summary", "timeline", "details"].map(id => ({ id, label: id, content: createElement("p", {}, id) })),
    }), { createNodeMock: () => ({ focus }) });
  });
  const tabs = () => tree.root.findAllByProps({ role: "tab" });
  const press = async (index: number, key: string) => {
    const preventDefault = jest.fn();
    await act(async () => tabs()[index].props.onKeyDown({ key, preventDefault }));
    expect(preventDefault).toHaveBeenCalled();
  };
  await press(0, "ArrowLeft");
  expect(tabs().map((tab: { props: { tabIndex: number } }) => tab.props.tabIndex)).toEqual([-1, -1, 0]);
  await press(2, "Home");
  await press(0, "ArrowRight");
  const selected = tabs()[1].props;
  const panel = tree.root.findAllByProps({ role: "tabpanel" })[1].props;
  expect(selected["aria-selected"]).toBe(true);
  expect(selected["aria-controls"]).toBe(panel.id);
  expect(panel["aria-labelledby"]).toBe(selected.id);
  expect(focus).toHaveBeenCalledTimes(3);
  await act(async () => tree.unmount());
});

it("supports controlled activePanelId and onSelectPanel for cross-component tab switching", async () => {
  const onSelectPanel = jest.fn();
  let tree: ReturnType<typeof create>;
  await act(async () => {
    tree = create(createElement(SessionReviewWorkspace, {
      player: createElement("video"),
      activePanelId: "guidance",
      onSelectPanel,
      panels: [
        { id: "summary", label: "영상 요약", content: createElement("p", {}, "요약") },
        { id: "guidance", label: "세그먼트·가이드", content: createElement("p", {}, "가이드") },
      ],
    }));
  });
  expect(tree.root.findAllByProps({ role: "tabpanel" }).map((p: { props: { hidden: boolean } }) => p.props.hidden)).toEqual([true, false]);
  const summaryTab = tree.root.findAllByProps({ role: "tab" })[0];
  await act(async () => summaryTab.props.onClick());
  expect(onSelectPanel).toHaveBeenCalledWith("summary");
  await act(async () => tree.unmount());
});

it("renders VideoTransportBar with step buttons, highlight markers, and clamping", async () => {
  expect(clampSeekTime(-5, 100)).toBe(0);
  expect(clampSeekTime(125, 100)).toBe(100);
  expect(clampSeekTime(42.5, 100)).toBe(42.5);
  expect(formatPreciseTime(82.4)).toBe("1:22.4");

  const onSeek = jest.fn();
  const onTogglePlay = jest.fn();
  const onRateChange = jest.fn();

  let tree: ReturnType<typeof create>;
  await act(async () => {
    tree = create(createElement(VideoTransportBar, {
      currentTime: 20,
      duration: 120,
      isPaused: true,
      playbackRate: 1,
      canControl: true,
      chunks: [{ id: 1, chunk_index: 0, media_start_secs: 0, media_end_secs: 60, status: "COMPLETED" } as any],
      highlights: [{ startSeconds: 45, endSeconds: 50, startLabel: "00:45", endLabel: "00:50", type: "worst_form", reason: "허리 주의" }],
      onSeek,
      onTogglePlay,
      onRateChange,
    }));
  });

  const stepMinus5 = tree.root.findByProps({ "aria-label": "-5초 이동" });
  const stepPlus1 = tree.root.findByProps({ "aria-label": "+1초 이동" });
  const stepMinus10AtStart = tree.root.findByProps({ "aria-label": "-10초 이동" });

  await act(async () => stepMinus5.props.onClick());
  expect(onSeek).toHaveBeenCalledWith(15);

  await act(async () => stepPlus1.props.onClick());
  expect(onSeek).toHaveBeenCalledWith(21);

  await act(async () => stepMinus10AtStart.props.onClick());
  expect(onSeek).toHaveBeenCalledWith(10);

  const playBtn = tree.root.findByProps({ "aria-label": "영상 재생" });
  await act(async () => playBtn.props.onClick());
  expect(onTogglePlay).toHaveBeenCalledTimes(1);

  const rateSelect = tree.root.findByProps({ "aria-label": "재생 배속" });
  await act(async () => rateSelect.props.onChange({ target: { value: "1.5" } }));
  expect(onRateChange).toHaveBeenCalledWith(1.5);

  await act(async () => tree.unmount());
});

it("renders clickable timestamp seek buttons in AnalysisMarkdown when onSeek is provided", async () => {
  const onSeek = jest.fn();
  let tree: ReturnType<typeof create>;
  await act(async () => {
    tree = create(createElement(AnalysisMarkdown, {
      text: "운동 중 01:22 구간에서 무릎 각도를 확인하세요.",
      onSeek,
    }));
  });
  const seekBtn = tree.root.findByProps({ title: "01:22 시점으로 영상 이동" });
  await act(async () => seekBtn.props.onClick());
  expect(onSeek).toHaveBeenCalledWith(82);
  await act(async () => tree.unmount());
});

it("mutes the ChunkInspector video element by default", async () => {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  client.setQueryData(["chunk-play-url", "session-1", 1], {
    download_url: "https://example.com/chunk-0.mp4",
    source_kind: "chunk",
    media_start_secs: 0,
    media_end_secs: 10,
  });

  let tree: ReturnType<typeof create>;
  await act(async () => {
    tree = create(createElement(QueryClientProvider, { client }, createElement(ChunkInspector, {
      sessionId: "session-1",
      chunk: { id: 1, chunk_index: 0, status: "COMPLETED", media_start_secs: 0, media_end_secs: 10 } as any,
      runs: [],
      runsLoading: false,
      creatingRun: false,
      onCreateRun: () => {},
      onCorrect: () => {},
      onUseCandidate: () => {},
    })));
  });

  const video = tree.root.findByType("video");
  expect(video.props.muted).toBe(true);
  expect(video.props.playsInline).toBe(true);
  await act(async () => tree.unmount());
  client.clear();
});

describe("mini player preference and compact docking", () => {
  const originalIntersectionObserver = Object.getOwnPropertyDescriptor(
    globalThis,
    "IntersectionObserver",
  );
  const originalLocalStorage = Object.getOwnPropertyDescriptor(
    globalThis,
    "localStorage",
  );

  function installMemoryStorage(initial?: Record<string, string>) {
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

  function installMockObserver() {
    let latestCallback: IntersectionObserverCallback | null = null;
    const observe = jest.fn();
    const disconnect = jest.fn();
    class MockIntersectionObserver {
      constructor(callback: IntersectionObserverCallback) {
        latestCallback = callback;
      }
      observe = observe;
      disconnect = disconnect;
      unobserve = jest.fn();
      takeRecords = () => [];
      root = null;
      rootMargin = "";
      thresholds = [];
    }
    Object.defineProperty(globalThis, "IntersectionObserver", {
      configurable: true,
      writable: true,
      value: MockIntersectionObserver,
    });
    return {
      observe,
      disconnect,
      trigger: (isIntersecting: boolean) => {
        latestCallback?.(
          [{ isIntersecting } as IntersectionObserverEntry],
          {} as IntersectionObserver,
        );
      },
    };
  }

  afterEach(() => {
    if (originalIntersectionObserver) {
      Object.defineProperty(
        globalThis,
        "IntersectionObserver",
        originalIntersectionObserver,
      );
    } else {
      delete (globalThis as { IntersectionObserver?: unknown }).IntersectionObserver;
    }
    if (originalLocalStorage) {
      Object.defineProperty(globalThis, "localStorage", originalLocalStorage);
    } else {
      delete (globalThis as { localStorage?: unknown }).localStorage;
    }
  });

  it("reads and writes the mini player preference with an enabled default", () => {
    const store = new Map<string, string>();
    const storage = {
      getItem: (key: string) => store.get(key) ?? null,
      setItem: (key: string, value: string) => void store.set(key, value),
    };
    expect(readMiniPlayerPreference(storage)).toBe(true);
    writeMiniPlayerPreference(false, storage);
    expect(store.get(MINI_PLAYER_STORAGE_KEY)).toBe("off");
    expect(readMiniPlayerPreference(storage)).toBe(false);
    writeMiniPlayerPreference(true, storage);
    expect(store.get(MINI_PLAYER_STORAGE_KEY)).toBe("on");
    expect(readMiniPlayerPreference(storage)).toBe(true);

    const throwingStorage = {
      getItem: () => {
        throw new Error("denied");
      },
      setItem: () => {
        throw new Error("denied");
      },
    };
    expect(readMiniPlayerPreference(throwingStorage)).toBe(true);
    expect(() => writeMiniPlayerPreference(false, throwingStorage)).not.toThrow();
  });

  it("supports docking, minimizing, disabling persistently, and re-enabling without unmounting the player", async () => {
    const { store } = installMemoryStorage();
    const observer = installMockObserver();
    const mounted = jest.fn();
    const unmounted = jest.fn();
    const scrollIntoView = jest.fn();
    const playerStates: ReviewPlayerState[] = [];

    function Player({ state }: { state: ReviewPlayerState }) {
      playerStates.push(state);
      useEffect(() => {
        mounted();
        return unmounted;
      }, []);
      return createElement("video", { src: "original.mp4" });
    }

    let tree: ReturnType<typeof create>;
    await act(async () => {
      tree = create(
        createElement(SessionReviewWorkspace, {
          player: (state) => createElement(Player, { state }),
          panels: [
            { id: "summary", label: "영상 요약", content: createElement("p", {}, "요약") },
          ],
        }),
        {
          createNodeMock: () => ({
            offsetHeight: 420,
            scrollIntoView,
            focus: jest.fn(),
            scrollTop: 0,
          }),
        },
      );
    });

    expect(observer.observe).toHaveBeenCalledTimes(1);
    const reviewPlayer = () => tree.root.findByProps({ "data-testid": "review-player" });
    expect(reviewPlayer().props["data-docked"]).toBe("false");
    expect(reviewPlayer().props["data-mini-player-enabled"]).toBe("true");
    expect(playerStates[playerStates.length - 1]).toEqual({
      isDocked: false,
      isMinimized: false,
    });

    await act(async () => {
      observer.trigger(false);
    });
    expect(reviewPlayer().props["data-docked"]).toBe("true");
    expect(reviewPlayer().props["data-minimized"]).toBe("false");
    expect(playerStates[playerStates.length - 1]).toEqual({
      isDocked: true,
      isMinimized: false,
    });

    const placeholder = tree.root.findByProps({ "aria-hidden": "true" });
    expect(placeholder.props.style).toEqual({ height: "420px" });

    const scrollBtn = tree.root.findByProps({ "aria-label": "원래 위치로 이동" });
    await act(async () => scrollBtn.props.onClick());
    expect(scrollIntoView).toHaveBeenCalledWith({
      behavior: "smooth",
      block: "start",
    });

    const minimizeBtn = tree.root.findByProps({ "aria-label": "미니 플레이어 최소화" });
    await act(async () => minimizeBtn.props.onClick());
    expect(reviewPlayer().props["data-minimized"]).toBe("true");
    expect(playerStates[playerStates.length - 1]).toEqual({
      isDocked: true,
      isMinimized: true,
    });

    const expandBtn = tree.root.findByProps({ "aria-label": "미니 플레이어 영상 펼치기" });
    await act(async () => expandBtn.props.onClick());
    expect(reviewPlayer().props["data-minimized"]).toBe("false");

    const disableBtn = tree.root.findByProps({ "aria-label": "미니 플레이어 끄기" });
    await act(async () => disableBtn.props.onClick());
    expect(store.get(MINI_PLAYER_STORAGE_KEY)).toBe("off");
    expect(reviewPlayer().props["data-docked"]).toBe("false");
    expect(reviewPlayer().props["data-mini-player-enabled"]).toBe("false");
    expect(observer.disconnect).toHaveBeenCalled();

    const footerToggleOff = tree.root.findByProps({
      "aria-label": "스크롤 시 미니 플레이어 자동 표시",
    });
    expect(footerToggleOff.props["aria-pressed"]).toBe(false);
    expect(footerToggleOff.children).toEqual(["미니 플레이어: 꺼짐"]);

    await act(async () => footerToggleOff.props.onClick());
    expect(store.get(MINI_PLAYER_STORAGE_KEY)).toBe("on");
    expect(reviewPlayer().props["data-mini-player-enabled"]).toBe("true");
    expect(observer.observe).toHaveBeenCalledTimes(2);

    const footerToggleOn = tree.root.findByProps({
      "aria-label": "스크롤 시 미니 플레이어 자동 표시",
    });
    expect(footerToggleOn.props["aria-pressed"]).toBe(true);
    expect(footerToggleOn.children).toEqual(["미니 플레이어: 켜짐"]);

    expect(tree.root.findAllByType("video")).toHaveLength(1);
    expect(mounted).toHaveBeenCalledTimes(1);
    expect(unmounted).not.toHaveBeenCalled();

    await act(async () => tree.unmount());
  });

  it("does not observe or dock when mini player preference starts off", async () => {
    installMemoryStorage({ [MINI_PLAYER_STORAGE_KEY]: "off" });
    const observer = installMockObserver();

    let tree: ReturnType<typeof create>;
    await act(async () => {
      tree = create(
        createElement(SessionReviewWorkspace, {
          player: createElement("video"),
          panels: [
            { id: "summary", label: "영상 요약", content: createElement("p", {}, "요약") },
          ],
        }),
      );
    });

    expect(observer.observe).not.toHaveBeenCalled();
    const reviewPlayer = tree.root.findByProps({ "data-testid": "review-player" });
    expect(reviewPlayer.props["data-docked"]).toBe("false");
    expect(reviewPlayer.props["data-mini-player-enabled"]).toBe("false");

    const toggle = tree.root.findByProps({
      "aria-label": "스크롤 시 미니 플레이어 자동 표시",
    });
    expect(toggle.props["aria-pressed"]).toBe(false);
    expect(toggle.children).toEqual(["미니 플레이어: 꺼짐"]);

    await act(async () => tree.unmount());
  });

  it("renders compact VideoTransportBar controls in docked expanded and minimized modes", async () => {
    const onSeek = jest.fn();
    const onTogglePlay = jest.fn();
    const onRateChange = jest.fn();

    let tree: ReturnType<typeof create>;
    await act(async () => {
      tree = create(
        createElement(VideoTransportBar, {
          currentTime: 20,
          duration: 120,
          isPaused: true,
          playbackRate: 1,
          canControl: true,
          docked: "expanded",
          chunks: [
            { id: 1, chunk_index: 0, media_start_secs: 0, media_end_secs: 60, status: "COMPLETED" } as any,
          ],
          highlights: [
            {
              startSeconds: 45,
              endSeconds: 50,
              startLabel: "00:45",
              endLabel: "00:50",
              type: "worst_form",
              reason: "허리 주의",
            },
          ],
          onSeek,
          onTogglePlay,
          onRateChange,
        }),
      );
    });

    expect(tree.root.findAllByProps({ "data-testid": "mini-timeline-track" })).toHaveLength(1);
    expect(tree.root.findAllByProps({ "aria-label": "재생 배속" })).toHaveLength(0);
    expect(tree.root.findAllByProps({ "aria-label": "-10초 이동" })).toHaveLength(0);
    expect(tree.root.findAllByProps({ "aria-label": "-1초 이동" })).toHaveLength(0);
    expect(tree.root.findAllByProps({ "aria-label": "+1초 이동" })).toHaveLength(0);
    expect(tree.root.findAllByProps({ "aria-label": "+10초 이동" })).toHaveLength(0);
    expect(tree.root.findAllByType("button").map((b: any) => b.children.join(""))).toEqual([
      "▶",
      "-5s",
      "+5s",
    ]);

    await act(async () => tree.root.findByProps({ "aria-label": "-5초 이동" }).props.onClick());
    expect(onSeek).toHaveBeenCalledWith(15);
    await act(async () => tree.root.findByProps({ "aria-label": "+5초 이동" }).props.onClick());
    expect(onSeek).toHaveBeenCalledWith(25);
    await act(async () => tree.root.findByProps({ "aria-label": "영상 재생" }).props.onClick());
    expect(onTogglePlay).toHaveBeenCalledTimes(1);

    await act(async () => {
      tree.update(
        createElement(VideoTransportBar, {
          currentTime: 20,
          duration: 120,
          isPaused: false,
          playbackRate: 1,
          canControl: true,
          docked: "minimized",
          onSeek,
          onTogglePlay,
          onRateChange,
        }),
      );
    });

    expect(tree.root.findAllByProps({ "data-testid": "mini-timeline-track" })).toHaveLength(0);
    expect(tree.root.findAllByProps({ "aria-label": "-5초 이동" })).toHaveLength(1);
    expect(tree.root.findAllByProps({ "aria-label": "+5초 이동" })).toHaveLength(1);
    expect(tree.root.findByProps({ "aria-label": "영상 일시정지" }).children).toEqual(["⏸"]);

    await act(async () => tree.unmount());
  });

  it("marks TrackingBoxOverlay controls with data-tracking-overlay-controls", async () => {
    const videoRef = { current: null };
    let tree: ReturnType<typeof create>;
    await act(async () => {
      tree = create(
        createElement(TrackingBoxOverlay, {
          videoRef,
          chunks: [],
        }),
      );
    });

    const controls = tree.root.findByProps({ "data-tracking-overlay-controls": "true" });
    expect(controls.props["data-tracking-overlay"]).toBe("true");
    await act(async () => tree.unmount());
  });

  it("defaults mini player off on mobile viewports while honoring explicit overrides", () => {
    const originalWindow = Object.getOwnPropertyDescriptor(globalThis, "window");
    const store = new Map<string, string>();
    const storage = {
      getItem: (key: string) => store.get(key) ?? null,
      setItem: (key: string, value: string) => void store.set(key, value),
    };

    try {
      Object.defineProperty(globalThis, "window", {
        configurable: true,
        writable: true,
        value: {
          matchMedia: jest.fn(() => ({ matches: true })),
        },
      });
      expect(readMiniPlayerPreference(storage)).toBe(false);
      writeMiniPlayerPreference(true, storage);
      expect(readMiniPlayerPreference(storage)).toBe(true);
      store.clear();
      expect(readMiniPlayerPreference(storage, true)).toBe(true);
      expect(readMiniPlayerPreference(storage, false)).toBe(false);
    } finally {
      if (originalWindow) {
        Object.defineProperty(globalThis, "window", originalWindow);
      } else {
        delete (globalThis as { window?: unknown }).window;
      }
    }
  });

  it("groups tool panels under 검토·도구 sub-tabs while keeping video and state mounted", async () => {
    const mounted = jest.fn();
    const unmounted = jest.fn();
    function Player() {
      useEffect(() => {
        mounted();
        return unmounted;
      }, []);
      return createElement("video", { src: "original.mp4" });
    }
    function DraftInput() {
      const [val, setVal] = useState("10");
      return createElement("input", {
        value: val,
        onChange: (e: { target: { value: string } }) => setVal(e.target.value),
      });
    }

    const panels = [
      { id: "summary", label: "요약", group: "primary" as const, content: createElement("p", {}, "요약 본문") },
      { id: "performance", label: "수행 확정", group: "primary" as const, badge: "2/5", content: createElement(DraftInput) },
      { id: "timeline", label: "시계열", group: "primary" as const, content: createElement("p", {}, "차트") },
      { id: "guidance", label: "구간 피드백", group: "tools" as const, badge: "108", content: createElement("p", {}, "청크 목록") },
      { id: "details", label: "세션 정보·재분석", group: "tools" as const, content: createElement("p", {}, "재분석") },
      { id: "device", label: "온디바이스 AI", group: "tools" as const, content: createElement("p", {}, "온디바이스") },
    ];

    let tree: ReturnType<typeof create>;
    await act(async () => {
      tree = create(
        createElement(SessionReviewWorkspace, {
          player: createElement(Player),
          panels,
        }),
      );
    });

    const primaryTablist = tree.root.findByProps({ "aria-label": "확인할 분석" });
    const topTabButtons = primaryTablist.findAllByProps({ role: "tab" });
    expect(
      topTabButtons.map((btn: any) => btn.findAllByType("span")[0].children.join("")),
    ).toEqual([
      "요약",
      "수행 확정",
      "시계열",
      "검토·도구",
    ]);
    expect(tree.root.findAllByProps({ "aria-label": "검토 및 고급 도구" })).toHaveLength(0);

    // Edit input on primary panel
    await act(async () => topTabButtons[1].props.onClick());
    await act(async () => tree.root.findByType("input").props.onChange({ target: { value: "42" } }));

    // Open 검토·도구 -> activates first tool panel ("guidance") and reveals sub-tabs
    await act(async () => topTabButtons[3].props.onClick());
    const toolsTablist = tree.root.findByProps({ "aria-label": "검토 및 고급 도구" });
    const subTabs = toolsTablist.findAllByProps({ role: "tab" });
    expect(
      subTabs.map((btn: any) => btn.findAllByType("span")[0].children.join("")),
    ).toEqual([
      "구간 피드백",
      "세션 정보·재분석",
      "온디바이스 AI",
    ]);
    expect(subTabs[0].props["aria-selected"]).toBe(true);

    // Switch to details sub-tab, then back to performance
    await act(async () => subTabs[1].props.onClick());
    expect(
      tree.root.findAllByProps({ role: "tabpanel" }).map((p: any) => p.props.hidden),
    ).toEqual([true, true, true, true, false, true]);

    await act(async () => topTabButtons[1].props.onClick());
    expect(tree.root.findByType("input").props.value).toBe("42");

    // Controlled activePanelId targeting a tool tab opens sub-tabs automatically
    await act(async () => {
      tree.update(
        createElement(SessionReviewWorkspace, {
          player: createElement(Player),
          activePanelId: "details",
          panels,
        }),
      );
    });
    expect(
      tree.root.findByProps({ "aria-label": "검토 및 고급 도구" })
        .findAllByProps({ role: "tab" })[1].props["aria-selected"],
    ).toBe(true);

    expect(tree.root.findAllByType("video")).toHaveLength(1);
    expect(mounted).toHaveBeenCalledTimes(1);
    expect(unmounted).not.toHaveBeenCalled();

    await act(async () => tree.unmount());
  });

  it("toggles VideoTransportBar mobile playback options and renders optionsSlot", async () => {
    let tree: ReturnType<typeof create>;
    await act(async () => {
      tree = create(
        createElement(VideoTransportBar, {
          currentTime: 10,
          duration: 100,
          isPaused: true,
          playbackRate: 1.25,
          canControl: true,
          optionsSummary: "1.25x · Original",
          optionsSlot: createElement("div", { "data-testid": "video-kind-slot" }, "Original"),
          onSeek: jest.fn(),
          onTogglePlay: jest.fn(),
          onRateChange: jest.fn(),
        }),
      );
    });

    const toggleBtn = tree.root.findByProps({ "aria-label": "영상 재생 옵션" });
    expect(toggleBtn.props["aria-expanded"]).toBe(false);
    expect(tree.root.findByProps({ "data-testid": "video-kind-slot" })).toBeDefined();

    await act(async () => toggleBtn.props.onClick());
    expect(
      tree.root.findByProps({ "aria-label": "영상 재생 옵션" }).props["aria-expanded"],
    ).toBe(true);

    await act(async () => tree.unmount());
  });

  it("configures remarkGfm with singleTilde: false in AnalysisMarkdown", async () => {
    mockLastRemarkPlugins = undefined;
    let tree: ReturnType<typeof create>;
    await act(async () => {
      tree = create(
        createElement(AnalysisMarkdown, {
          text: "10~15회 후 20~30초 휴식",
        }),
      );
    });

    expect(Array.isArray(mockLastRemarkPlugins)).toBe(true);
    const plugins = mockLastRemarkPlugins as unknown[][];
    expect(plugins[0][1]).toEqual({ singleTilde: false });
    await act(async () => tree.unmount());
  });
});
