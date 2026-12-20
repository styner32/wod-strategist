import React, {
  createContext,
  useContext,
  useEffect,
  useMemo,
  useState,
} from "react";
import { View } from "react-native";
import { showPreviewToast } from "./previewFeedback";

export type RouteParams = Record<string, string>;

export interface PreviewRoute {
  pathname: string;
  params: RouteParams;
}

type HrefInput =
  | string
  | {
      pathname: string;
      params?: Record<string, unknown>;
    };

const TAB_NAMES = new Set(["index", "train", "history", "stretches", "profile"]);

const DISABLED_ROUTE_PREFIXES = [
  "/workout/setup",
  "/workout/record",
  "/workout/pose-debug",
  "/upload",
  "/queue",
  "/profiles",
  "/profile-edit",
  "/settings/",
  "/login",
];

function isDisabledRoute(pathname: string): boolean {
  return DISABLED_ROUTE_PREFIXES.some(
    (prefix) => pathname === prefix || pathname.startsWith(prefix),
  );
}

function normalizePathname(raw: string): string {
  const path = raw.startsWith("/") ? raw : `/${raw}`;
  if (path === "/" || path === "/(tabs)" || path === "/(tabs)/") {
    return "/(tabs)/index";
  }
  if (path === "/index") return "/(tabs)/index";
  if (TAB_NAMES.has(path.slice(1))) return `/(tabs)/${path.slice(1)}`;
  return path.length > 1 && path.endsWith("/") ? path.slice(0, -1) : path;
}

function parseHref(input: HrefInput): PreviewRoute {
  if (typeof input === "string") {
    const qIdx = input.indexOf("?");
    const rawPath = qIdx === -1 ? input : input.slice(0, qIdx);
    const search = qIdx === -1 ? "" : input.slice(qIdx + 1);
    const params: RouteParams = {};
    if (search) {
      for (const [k, v] of new URLSearchParams(search).entries()) {
        params[k] = v;
      }
    }
    return matchDynamicRoute(normalizePathname(rawPath), params);
  }

  const params: RouteParams = {};
  if (input.params) {
    for (const [k, v] of Object.entries(input.params)) {
      if (v !== undefined && v !== null) {
        params[k] = String(v);
      }
    }
  }
  return matchDynamicRoute(normalizePathname(input.pathname), params);
}

function matchDynamicRoute(pathname: string, params: RouteParams): PreviewRoute {
  if (pathname.startsWith("/stretch/") && pathname !== "/stretch/[key]") {
    const key = decodeURIComponent(pathname.slice("/stretch/".length));
    return { pathname: "/stretch/[key]", params: { ...params, key } };
  }
  if (pathname.startsWith("/history/") && pathname !== "/history/[sessionId]") {
    const sessionId = decodeURIComponent(pathname.slice("/history/".length));
    return { pathname: "/history/[sessionId]", params: { ...params, sessionId } };
  }
  return { pathname, params };
}

function formatRouteHash(route: PreviewRoute): string {
  let path = route.pathname;
  const params = new URLSearchParams();
  if (path === "/stretch/[key]" && route.params.key) {
    path = `/stretch/${encodeURIComponent(route.params.key)}`;
    for (const [k, v] of Object.entries(route.params)) {
      if (k !== "key") params.set(k, v);
    }
  } else if (path === "/history/[sessionId]" && route.params.sessionId) {
    path = `/history/${encodeURIComponent(route.params.sessionId)}`;
    for (const [k, v] of Object.entries(route.params)) {
      if (k !== "sessionId") params.set(k, v);
    }
  } else {
    for (const [k, v] of Object.entries(route.params)) {
      params.set(k, v);
    }
  }
  const qs = params.toString();
  return `#${path}${qs ? `?${qs}` : ""}`;
}

function readInitialRoute(): PreviewRoute {
  if (typeof window !== "undefined" && window.location.hash.startsWith("#/")) {
    return parseHref(window.location.hash.slice(1));
  }
  return { pathname: "/(tabs)/index", params: {} };
}

let stack: PreviewRoute[] = [readInitialRoute()];
const routeListeners = new Set<() => void>();
const registeredTabScreens = new Map<string, React.ComponentType<any>>();

export function registerPreviewTabScreens(
  screens: Record<string, React.ComponentType<any>>,
) {
  for (const [name, comp] of Object.entries(screens)) {
    registeredTabScreens.set(name, comp);
  }
}

function emitRoute() {
  for (const listener of routeListeners) listener();
}

function syncHash(route: PreviewRoute, replace = false) {
  if (typeof window === "undefined") return;
  const nextHash = formatRouteHash(route);
  if (window.location.hash === nextHash) return;
  try {
    if (replace) {
      window.history.replaceState(null, "", nextHash);
    } else {
      window.history.pushState(null, "", nextHash);
    }
  } catch {
    window.location.hash = nextHash;
  }
}

if (typeof window !== "undefined") {
  window.addEventListener("hashchange", () => {
    const hash = window.location.hash;
    if (!hash.startsWith("#/")) return;
    const next = parseHref(hash.slice(1));
    const current = stack[stack.length - 1];
    if (formatRouteHash(current) === formatRouteHash(next)) return;
    stack = [next];
    emitRoute();
  });
}

function handleDisabledNotice(pathname: string) {
  const isKo =
    typeof navigator !== "undefined" &&
    (navigator.language || "").toLowerCase().startsWith("ko");
  const label = pathname.startsWith("/workout/setup") ||
    pathname.startsWith("/workout/record") ||
    pathname.startsWith("/workout/pose-debug") ||
    pathname.startsWith("/upload") ||
    pathname.startsWith("/queue")
    ? isKo
      ? "촬영·업로드·큐 기능은 네이티브 앱 전용입니다 (읽기 전용 프리뷰)."
      : "Camera, upload, and queue flows require the native app (read-only preview)."
    : isKo
      ? "프로필 변경·계정 관리 기능은 읽기 전용 프리뷰에서 비활성화되어 있습니다."
      : "Profile editing and account actions are disabled in read-only preview.";
  showPreviewToast(label);
}

function navigateTo(input: HrefInput, mode: "push" | "replace" | "navigate") {
  const route = parseHref(input);
  if (isDisabledRoute(route.pathname)) {
    handleDisabledNotice(route.pathname);
    return;
  }
  if (mode === "replace") {
    stack = [...stack.slice(0, -1), route];
    syncHash(route, true);
  } else if (mode === "navigate") {
    // Switching back to a tab collapses pushed stack screens cleanly
    if (route.pathname.startsWith("/(tabs)/")) {
      stack = [route];
    } else {
      stack = [...stack, route];
    }
    syncHash(route, false);
  } else {
    stack = [...stack, route];
    syncHash(route, false);
  }
  emitRoute();
}

export const router = {
  push: (href: HrefInput) => navigateTo(href, "push"),
  replace: (href: HrefInput) => navigateTo(href, "replace"),
  navigate: (href: HrefInput) => navigateTo(href, "navigate"),
  canGoBack: () => stack.length > 1,
  back: () => {
    if (stack.length > 1) {
      stack = stack.slice(0, -1);
      syncHash(stack[stack.length - 1], true);
      emitRoute();
    } else {
      stack = [{ pathname: "/(tabs)/index", params: {} }];
      syncHash(stack[0], true);
      emitRoute();
    }
  },
  dismissAll: () => {
    stack = [{ pathname: "/(tabs)/index", params: {} }];
    syncHash(stack[0], true);
    emitRoute();
  },
  setParams: (nextParams: Record<string, unknown>) => {
    const current = stack[stack.length - 1];
    const merged: RouteParams = { ...current.params };
    for (const [k, v] of Object.entries(nextParams)) {
      if (v === undefined || v === null) {
        delete merged[k];
      } else {
        merged[k] = String(v);
      }
    }
    stack = [...stack.slice(0, -1), { ...current, params: merged }];
    syncHash(stack[stack.length - 1], true);
    emitRoute();
  },
};

export function useRouter() {
  return router;
}

export function usePreviewRoute(): PreviewRoute {
  const [, forceUpdate] = useState(0);
  useEffect(() => {
    const listener = () => forceUpdate((n) => n + 1);
    routeListeners.add(listener);
    return () => {
      routeListeners.delete(listener);
    };
  }, []);
  return stack[stack.length - 1];
}

export function useLocalSearchParams<
  T extends Record<string, string | undefined> = Record<string, string>,
>(): T {
  const route = usePreviewRoute();
  return route.params as T;
}

export const FocusContext = createContext<boolean>(true);

export function useIsFocused(): boolean {
  return useContext(FocusContext);
}

export function useFocusEffect(effect: () => void | (() => void)): void {
  const isFocused = useContext(FocusContext);
  useEffect(() => {
    if (!isFocused) return;
    return effect();
  }, [isFocused, effect]);
}

interface TabsScreenProps {
  name: string;
  options?: Record<string, any>;
}

function TabsScreen(_props: TabsScreenProps) {
  return null;
}

interface TabsProps {
  tabBar?: (props: any) => React.ReactNode;
  screenOptions?: Record<string, any>;
  children?: React.ReactNode;
}

export function Tabs({ tabBar, screenOptions, children }: TabsProps) {
  const route = usePreviewRoute();
  const screens = useMemo(() => {
    const list: { name: string; options: Record<string, any> }[] = [];
    React.Children.forEach(children, (child) => {
      if (React.isValidElement(child)) {
        const props = child.props as TabsScreenProps;
        if (props?.name) {
          list.push({ name: props.name, options: props.options ?? {} });
        }
      }
    });
    return list;
  }, [children]);

  const activeName = route.pathname.startsWith("/(tabs)/")
    ? route.pathname.slice("/(tabs)/".length)
    : "index";
  const activeIndex = Math.max(
    0,
    screens.findIndex((s) => s.name === activeName),
  );
  const currentTabName = screens[activeIndex]?.name ?? "index";
  const ActiveComponent = registeredTabScreens.get(currentTabName) ?? null;

  const routes = useMemo(
    () =>
      screens.map((s) => ({
        key: `tab-${s.name}`,
        name: s.name,
        params: s.name === currentTabName ? route.params : undefined,
      })),
    [screens, currentTabName, route.params],
  );

  const descriptors = useMemo(() => {
    const map: Record<string, { options: Record<string, any> }> = {};
    for (const s of screens) {
      map[`tab-${s.name}`] = { options: s.options };
    }
    return map;
  }, [screens]);

  const navigation = useMemo(
    () => ({
      emit: () => ({ defaultPrevented: false }),
      navigate: (name: string, params?: Record<string, unknown>) => {
        navigateTo({ pathname: `/(tabs)/${name}`, params }, "navigate");
      },
    }),
    [],
  );

  return (
    <View
      style={[
        { flex: 1, position: "relative" },
        screenOptions?.sceneStyle ?? null,
      ]}
    >
      <View style={{ flex: 1 }}>
        {ActiveComponent ? <ActiveComponent /> : null}
      </View>
      {tabBar
        ? tabBar({
            state: { index: activeIndex, routes },
            descriptors,
            navigation,
            insets: { top: 0, right: 0, bottom: 0, left: 0 },
          })
        : null}
    </View>
  );
}

Tabs.Screen = TabsScreen;

function StackScreen(_props: { options?: Record<string, any> }) {
  return null;
}

export function Stack({ children }: { children?: React.ReactNode }) {
  return <>{children}</>;
}

Stack.Screen = StackScreen;
