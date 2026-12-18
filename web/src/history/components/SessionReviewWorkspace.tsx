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
  const [internalSelected, setInternalSelected] = useState(panels[0]?.id);
  const [miniPlayerEnabled, setMiniPlayerEnabled] = useState(() =>
    readMiniPlayerPreference(),
  );
  const [isOutOfView, setIsOutOfView] = useState(false);
  const [isMinimized, setIsMinimized] = useState(false);
  const [placeholderHeight, setPlaceholderHeight] = useState(0);
  const slotRef = useRef<HTMLDivElement>(null);
  const outOfViewRef = useRef(false);
  const buttons = useRef<(HTMLButtonElement | null)[]>([]);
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

  const selectPanel = (id: string) => {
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

  const navigate = (event: KeyboardEvent<HTMLButtonElement>, index: number) => {
    let next = index;
    if (event.key === "ArrowRight") next = (index + 1) % panels.length;
    else if (event.key === "ArrowLeft")
      next = (index + panels.length - 1) % panels.length;
    else if (event.key === "Home") next = 0;
    else if (event.key === "End") next = panels.length - 1;
    else return;
    event.preventDefault();
    selectPanel(panels[next].id);
    buttons.current[next]?.focus();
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
              ? `fixed bottom-[max(0.75rem,env(safe-area-inset-bottom))] right-[max(0.75rem,env(safe-area-inset-right))] z-40 w-56 sm:w-64 max-w-[calc(100vw-1.5rem)] rounded-xl border border-border bg-bg-elevated/95 p-2 shadow-lg backdrop-blur-md space-y-1.5 ${
                  isMinimized
                    ? "[&_video]:hidden [&_[data-tracking-overlay]]:hidden [&_[data-player-video-card]]:hidden"
                    : "[&_video]:max-h-32 sm:[&_video]:max-h-36 [&_[data-tracking-overlay-controls]]:hidden"
                }`
              : "min-w-0 space-y-3"
          }
        >
          {isDocked && (
            <div className="flex flex-wrap items-center justify-between gap-1 border-b border-border pb-1.5">
              <span className="text-[11px] font-semibold text-accent">
                미니
              </span>
              <div className="flex items-center gap-1">
                <button
                  type="button"
                  aria-expanded={!isMinimized}
                  aria-label={isMinimized ? "미니 플레이어 영상 펼치기" : "미니 플레이어 최소화"}
                  onClick={() => setIsMinimized((prev) => !prev)}
                  className="min-h-7 rounded border border-border px-1.5 py-0.5 text-[11px] font-medium text-text-secondary hover:bg-bg-tertiary hover:text-text-primary"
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
                  className="min-h-7 rounded border border-border px-1.5 py-0.5 text-[11px] font-medium text-text-secondary hover:bg-bg-tertiary hover:text-text-primary"
                >
                  원래 위치
                </button>
                <button
                  type="button"
                  aria-label="미니 플레이어 끄기"
                  onClick={() => handleSetMiniPlayerEnabled(false)}
                  className="min-h-7 rounded border border-border px-1.5 py-0.5 text-[11px] font-medium text-text-secondary hover:bg-bg-tertiary hover:text-text-primary"
                >
                  끄기
                </button>
              </div>
            </div>
          )}
          {typeof player === "function" ? player({ isDocked, isMinimized }) : player}
          {!isDocked && (
            <div className="flex flex-wrap items-center justify-between gap-2">
              <p className="min-w-0 flex-1 text-xs leading-relaxed text-text-muted">
                분석의 시간이나 시계열을 선택하면 이 영상의 해당 위치로 이동합니다. (단축키: ←/→ ±5초, Shift+←/→ ±1초, J/L ±10초, K 재생)
              </p>
              <button
                type="button"
                aria-pressed={miniPlayerEnabled}
                aria-label="스크롤 시 미니 플레이어 자동 표시"
                onClick={() => handleSetMiniPlayerEnabled(!miniPlayerEnabled)}
                className={`min-h-7 shrink-0 rounded-md border px-2 py-1 text-xs font-medium transition-colors ${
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
          className="flex flex-wrap gap-1 rounded-t-xl border border-border bg-bg-secondary p-2"
        >
          {panels.map((panel, index) => (
            <button
              key={panel.id}
              ref={(element) => {
                buttons.current[index] = element;
              }}
              id={`${prefix}-tab-${panel.id}`}
              type="button"
              role="tab"
              aria-selected={active === panel.id}
              aria-controls={`${prefix}-panel-${panel.id}`}
              tabIndex={active === panel.id ? 0 : -1}
              onClick={() => selectPanel(panel.id)}
              onKeyDown={(event) => navigate(event, index)}
              className={`rounded-lg px-3 py-2 text-sm font-medium transition-colors focus-visible:outline-2 focus-visible:outline-accent ${
                active === panel.id
                  ? "bg-accent/15 text-accent"
                  : "text-text-secondary hover:bg-bg-tertiary hover:text-text-primary"
              }`}
            >
              {panel.label}
            </button>
          ))}
        </div>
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
