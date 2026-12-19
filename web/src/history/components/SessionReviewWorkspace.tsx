import {
  useEffect,
  useId,
  useLayoutEffect,
  useRef,
  useState,
  type KeyboardEvent,
  type ReactNode,
} from "react";
import {
  readMiniPlayerPreference,
  writeMiniPlayerPreference,
} from "../miniPlayer";

export interface ReviewPanel {
  id: string;
  label: string;
  content: ReactNode;
  group?: "primary" | "tools";
  badge?: string;
}

export interface ReviewPlayerState {
  isDocked: boolean;
  isMinimized: boolean;
}

/** Keep one player and mounted editors while reviewing different evidence. */
export function SessionReviewWorkspace({
  player,
  panels,
  activePanelId,
  onSelectPanel,
}: {
  player: ReactNode | ((state: ReviewPlayerState) => ReactNode);
  panels: ReviewPanel[];
  activePanelId?: string;
  onSelectPanel?: (id: string) => void;
}) {
  const prefix = useId();
  const primaryPanels = panels.filter((panel) => panel.group !== "tools");
  const toolPanels = panels.filter((panel) => panel.group === "tools");
  const hasToolsGroup = toolPanels.length > 0;

  const [internalSelected, setInternalSelected] = useState(panels[0]?.id);
  const [lastToolId, setLastToolId] = useState<string | undefined>(
    () => toolPanels[0]?.id,
  );
  const [miniPlayerEnabled, setMiniPlayerEnabled] = useState(() =>
    readMiniPlayerPreference(),
  );
  const [isOutOfView, setIsOutOfView] = useState(false);
  const [isMinimized, setIsMinimized] = useState(false);
  const [placeholderHeight, setPlaceholderHeight] = useState(0);
  const slotRef = useRef<HTMLDivElement>(null);
  const outOfViewRef = useRef(false);
  const buttons = useRef<(HTMLButtonElement | null)[]>([]);
  const toolButtons = useRef<(HTMLButtonElement | null)[]>([]);
  const content = useRef<HTMLDivElement>(null);

  const isDocked = miniPlayerEnabled && isOutOfView;

  const handleSetMiniPlayerEnabled = (next: boolean) => {
    setMiniPlayerEnabled(next);
    writeMiniPlayerPreference(next);
    if (!next) {
      outOfViewRef.current = false;
      setIsOutOfView(false);
      setIsMinimized(false);
    }
  };

  const selected = activePanelId ?? internalSelected;
  const active = panels.some((panel) => panel.id === selected)
    ? selected
    : panels[0]?.id;

  const isToolActive =
    hasToolsGroup && toolPanels.some((panel) => panel.id === active);
  const activeToolId = isToolActive
    ? active
    : toolPanels.some((panel) => panel.id === lastToolId)
      ? lastToolId!
      : toolPanels[0]?.id;

  const selectPanel = (id: string) => {
    if (toolPanels.some((panel) => panel.id === id)) {
      setLastToolId(id);
    }
    setInternalSelected(id);
    onSelectPanel?.(id);
  };

  useLayoutEffect(() => {
    if (content.current) content.current.scrollTop = 0;
  }, [active]);

  useEffect(() => {
    if (!miniPlayerEnabled) return;
    const node = slotRef.current;
    if (!node || typeof IntersectionObserver === "undefined") return;
    const observer = new IntersectionObserver(
      (entries) => {
        const entry = entries[0];
        if (!entry) return;
        if (!entry.isIntersecting) {
          if (!outOfViewRef.current) {
            const measured = node.offsetHeight;
            if (measured > 0) setPlaceholderHeight(measured);
            outOfViewRef.current = true;
            setIsOutOfView(true);
          }
        } else if (outOfViewRef.current) {
          outOfViewRef.current = false;
          setIsOutOfView(false);
        }
      },
      { threshold: 0.05 },
    );
    observer.observe(node);
    return () => observer.disconnect();
  }, [miniPlayerEnabled]);

  const topTabs = [
    ...primaryPanels.map((panel) => ({
      kind: "panel" as const,
      id: panel.id,
      label: panel.label,
      badge: panel.badge,
      selected: active === panel.id,
    })),
    ...(hasToolsGroup && activeToolId
      ? [
          {
            kind: "tools" as const,
            id: activeToolId,
            label: "검토·도구",
            badge: String(toolPanels.length),
            selected: isToolActive,
          },
        ]
      : []),
  ];

  const navigate = (event: KeyboardEvent<HTMLButtonElement>, index: number) => {
    let next = index;
    if (event.key === "ArrowRight") next = (index + 1) % topTabs.length;
    else if (event.key === "ArrowLeft")
      next = (index + topTabs.length - 1) % topTabs.length;
    else if (event.key === "Home") next = 0;
    else if (event.key === "End") next = topTabs.length - 1;
    else return;
    event.preventDefault();
    selectPanel(topTabs[next].id);
    buttons.current[next]?.focus();
  };

  const navigateTools = (
    event: KeyboardEvent<HTMLButtonElement>,
    index: number,
  ) => {
    let next = index;
    if (event.key === "ArrowRight") next = (index + 1) % toolPanels.length;
    else if (event.key === "ArrowLeft")
      next = (index + toolPanels.length - 1) % toolPanels.length;
    else if (event.key === "Home") next = 0;
    else if (event.key === "End") next = toolPanels.length - 1;
    else return;
    event.preventDefault();
    selectPanel(toolPanels[next].id);
    toolButtons.current[next]?.focus();
  };

  return (
    <div className="grid min-w-0 grid-cols-1 items-start gap-5 lg:grid-cols-12">
      <div
        ref={slotRef}
        className="min-w-0 lg:sticky lg:top-20 lg:col-span-5"
      >
        {isDocked && (
          <div
            aria-hidden="true"
            style={placeholderHeight > 0 ? { height: `${placeholderHeight}px` } : undefined}
            className="flex min-h-48 items-center justify-center rounded-xl border border-dashed border-border bg-bg-secondary/30 p-4 text-xs text-text-muted"
          >
            영상이 우측 하단 미니 플레이어로 고정되어 있습니다.
          </div>
        )}
        <div
          data-testid="review-player"
          data-docked={isDocked ? "true" : "false"}
          data-minimized={isDocked && isMinimized ? "true" : "false"}
          data-mini-player-enabled={miniPlayerEnabled ? "true" : "false"}
          className={
            isDocked
              ? `fixed bottom-[calc(4.25rem+env(safe-area-inset-bottom))] md:bottom-[max(0.75rem,env(safe-area-inset-bottom))] right-[max(0.75rem,env(safe-area-inset-right))] z-40 w-56 sm:w-64 max-w-[calc(100vw-1.5rem)] rounded-xl border border-border bg-bg-elevated/95 p-2 shadow-lg backdrop-blur-md space-y-1.5 ${
                  isMinimized
                    ? "[&_video]:hidden [&_[data-tracking-overlay]]:hidden [&_[data-player-video-card]]:hidden"
                    : "[&_video]:max-h-32 sm:[&_video]:max-h-36 [&_[data-tracking-overlay-controls]]:hidden"
                }`
              : "min-w-0 space-y-3"
          }
        >
          {isDocked && (
            <div className="flex flex-wrap items-center justify-between gap-1 border-b border-border pb-1.5">
              <span className="text-xs font-semibold text-accent">
                미니
              </span>
              <div className="flex items-center gap-1">
                <button
                  type="button"
                  aria-expanded={!isMinimized}
                  aria-label={isMinimized ? "미니 플레이어 영상 펼치기" : "미니 플레이어 최소화"}
                  onClick={() => setIsMinimized((prev) => !prev)}
                  className="min-h-8 rounded border border-border px-2 py-0.5 text-xs font-medium text-text-secondary hover:bg-bg-tertiary hover:text-text-primary"
                >
                  {isMinimized ? "펼치기" : "최소화"}
                </button>
                <button
                  type="button"
                  aria-label="원래 위치로 이동"
                  onClick={() =>
                    slotRef.current?.scrollIntoView?.({
                      behavior: "smooth",
                      block: "start",
                    })
                  }
                  className="min-h-8 rounded border border-border px-2 py-0.5 text-xs font-medium text-text-secondary hover:bg-bg-tertiary hover:text-text-primary"
                >
                  원래 위치
                </button>
                <button
                  type="button"
                  aria-label="미니 플레이어 끄기"
                  onClick={() => handleSetMiniPlayerEnabled(false)}
                  className="min-h-8 rounded border border-border px-2 py-0.5 text-xs font-medium text-text-secondary hover:bg-bg-tertiary hover:text-text-primary"
                >
                  끄기
                </button>
              </div>
            </div>
          )}
          {typeof player === "function" ? player({ isDocked, isMinimized }) : player}
          {!isDocked && (
            <div className="flex flex-wrap items-center justify-between gap-2">
              <p className="hidden lg:block [@media(pointer:coarse)]:hidden min-w-0 flex-1 text-xs leading-relaxed text-text-muted">
                분석의 시간이나 시계열을 선택하면 이 영상의 해당 위치로 이동합니다. (단축키: ←/→ ±5초, Shift+←/→ ±1초, J/L ±10초, K 재생)
              </p>
              <button
                type="button"
                aria-pressed={miniPlayerEnabled}
                aria-label="스크롤 시 미니 플레이어 자동 표시"
                onClick={() => handleSetMiniPlayerEnabled(!miniPlayerEnabled)}
                className={`min-h-10 md:min-h-8 shrink-0 rounded-md border px-3 md:px-2.5 py-1.5 md:py-1 text-xs font-medium transition-colors ${
                  miniPlayerEnabled
                    ? "border-accent/40 bg-accent/10 text-accent hover:bg-accent/20"
                    : "border-border bg-bg-secondary text-text-secondary hover:bg-bg-tertiary hover:text-text-primary"
                }`}
              >
                {miniPlayerEnabled ? "미니 플레이어: 켜짐" : "미니 플레이어: 꺼짐"}
              </button>
            </div>
          )}
        </div>
      </div>

      <section
        aria-label="영상과 분석 함께 보기"
        className={`min-w-0 lg:sticky lg:top-20 lg:col-span-7 ${
          isDocked ? (isMinimized ? "pb-24 lg:pb-0" : "pb-56 lg:pb-0") : ""
        }`}
      >
        <div
          role="tablist"
          aria-label="확인할 분석"
          className="flex items-center gap-1 overflow-x-auto whitespace-nowrap rounded-t-xl border border-border bg-bg-secondary p-1.5"
        >
          {topTabs.map((tab, index) => {
            const tabId =
              tab.kind === "tools"
                ? `${prefix}-tab-tools`
                : `${prefix}-tab-${tab.id}`;
            return (
              <button
                key={tab.kind === "tools" ? "__tools__" : tab.id}
                ref={(element) => {
                  buttons.current[index] = element;
                }}
                id={tabId}
                type="button"
                role="tab"
                title={
                  tab.kind === "tools"
                    ? toolPanels.map((panel) => panel.label).join(" · ")
                    : undefined
                }
                aria-selected={tab.selected}
                aria-controls={`${prefix}-panel-${tab.id}`}
                tabIndex={tab.selected ? 0 : -1}
                onClick={() => selectPanel(tab.id)}
                onKeyDown={(event) => navigate(event, index)}
                className={`min-h-11 shrink-0 inline-flex items-center gap-1.5 rounded-lg px-3 py-2 text-sm font-medium transition-colors focus-visible:outline-2 focus-visible:outline-accent ${
                  tab.selected
                    ? "bg-accent/15 text-accent"
                    : "text-text-secondary hover:bg-bg-tertiary hover:text-text-primary"
                }`}
              >
                <span>{tab.label}</span>
                {tab.badge && (
                  <span className="rounded-full border border-current/25 bg-current/10 px-1.5 py-0.5 text-xs leading-none">
                    {tab.badge}
                  </span>
                )}
              </button>
            );
          })}
        </div>

        {isToolActive && (
          <div
            role="tablist"
            aria-label="검토 및 고급 도구"
            className="flex items-center gap-1 overflow-x-auto whitespace-nowrap border-x border-b border-border bg-bg-secondary/60 px-2 py-1.5"
          >
            {toolPanels.map((panel, index) => {
              const selectedTool = active === panel.id;
              return (
                <button
                  key={panel.id}
                  ref={(element) => {
                    toolButtons.current[index] = element;
                  }}
                  id={`${prefix}-tab-${panel.id}`}
                  type="button"
                  role="tab"
                  aria-selected={selectedTool}
                  aria-controls={`${prefix}-panel-${panel.id}`}
                  tabIndex={selectedTool ? 0 : -1}
                  onClick={() => selectPanel(panel.id)}
                  onKeyDown={(event) => navigateTools(event, index)}
                  className={`min-h-10 shrink-0 inline-flex items-center gap-1.5 rounded-md px-2.5 py-1.5 text-xs font-medium transition-colors focus-visible:outline-2 focus-visible:outline-accent ${
                    selectedTool
                      ? "bg-accent/15 text-accent border border-accent/30"
                      : "text-text-secondary hover:bg-bg-tertiary hover:text-text-primary"
                  }`}
                >
                  <span>{panel.label}</span>
                  {panel.badge && (
                    <span className="rounded-full border border-current/25 bg-current/10 px-1.5 py-0.5 text-xs leading-none">
                      {panel.badge}
                    </span>
                  )}
                </button>
              );
            })}
          </div>
        )}

        <div
          ref={content}
          className="relative rounded-b-xl border border-t-0 border-border bg-bg-secondary/30 p-3 lg:max-h-[calc(100dvh-12rem)] lg:overflow-y-auto lg:overscroll-contain lg:p-4"
        >
          {panels.map((panel) => (
            <div
              key={panel.id}
              id={`${prefix}-panel-${panel.id}`}
              role="tabpanel"
              aria-labelledby={`${prefix}-tab-${panel.id}`}
              hidden={active !== panel.id}
              tabIndex={0}
              className="space-y-4 focus-visible:outline-2 focus-visible:outline-accent"
            >
              {panel.content}
            </div>
          ))}
        </div>
      </section>
    </div>
  );
}
