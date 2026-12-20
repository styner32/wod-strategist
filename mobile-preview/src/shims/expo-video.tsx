import React, { useEffect, useMemo, useRef } from "react";
import { View, type StyleProp, type ViewStyle } from "react-native";

type ListenerMap = {
  timeUpdate: Set<(ev: { currentTime: number }) => void>;
  sourceLoad: Set<(ev: { duration: number }) => void>;
};

export interface WebVideoPlayer {
  loop: boolean;
  timeUpdateEventInterval: number;
  currentTime: number;
  play: () => void;
  pause: () => void;
  addListener: (
    eventName: keyof ListenerMap,
    listener: (ev: any) => void,
  ) => { remove: () => void };
  _attach: (video: HTMLVideoElement | null) => void;
  _src: string;
}

function normalizeSource(source: string | { uri?: string } | null | undefined): string {
  if (!source) return "";
  if (typeof source === "string") return source;
  return source.uri ?? "";
}

export function useVideoPlayer(
  source: string | { uri?: string } | null | undefined,
  setup?: (player: WebVideoPlayer) => void,
): WebVideoPlayer {
  const src = normalizeSource(source);
  const setupRef = useRef(setup);
  setupRef.current = setup;

  const player = useMemo<WebVideoPlayer>(() => {
    let el: HTMLVideoElement | null = null;
    let loop = false;
    let intervalSecs = 0.25;
    let pendingTime: number | null = null;
    let wantsPlay = false;
    let lastEmitMs = 0;

    const listeners: ListenerMap = {
      timeUpdate: new Set(),
      sourceLoad: new Set(),
    };

    const emitTimeUpdate = () => {
      if (!el) return;
      const now = Date.now();
      if (intervalSecs > 0 && now - lastEmitMs < intervalSecs * 1000) return;
      lastEmitMs = now;
      const ct = el.currentTime || 0;
      for (const fn of listeners.timeUpdate) fn({ currentTime: ct });
    };

    const onLoadedMetadata = () => {
      if (!el) return;
      const dur = Number.isFinite(el.duration) ? el.duration : 0;
      if (pendingTime !== null) {
        const target = pendingTime;
        pendingTime = null;
        try {
          el.currentTime = Math.max(0, Math.min(dur || target, target));
        } catch {
          // Ignore seek errors before ready
        }
      }
      for (const fn of listeners.sourceLoad) fn({ duration: dur });
      if (wantsPlay) {
        wantsPlay = false;
        void el.play().catch(() => {});
      }
    };

    const api: WebVideoPlayer = {
      _src: src,
      get loop() {
        return loop;
      },
      set loop(val: boolean) {
        loop = Boolean(val);
        if (el) el.loop = loop;
      },
      get timeUpdateEventInterval() {
        return intervalSecs;
      },
      set timeUpdateEventInterval(val: number) {
        intervalSecs = typeof val === "number" && val >= 0 ? val : 0.25;
      },
      get currentTime() {
        return el ? el.currentTime || 0 : pendingTime ?? 0;
      },
      set currentTime(val: number) {
        const target = Math.max(0, Number.isFinite(val) ? val : 0);
        if (el && el.readyState >= 1) {
          try {
            el.currentTime = target;
            lastEmitMs = 0;
            for (const fn of listeners.timeUpdate) fn({ currentTime: target });
          } catch {
            pendingTime = target;
          }
        } else {
          pendingTime = target;
        }
      },
      play() {
        if (el) {
          void el.play().catch(() => {});
        } else {
          wantsPlay = true;
        }
      },
      pause() {
        wantsPlay = false;
        el?.pause();
      },
      addListener(eventName, listener) {
        const set = listeners[eventName];
        set?.add(listener);
        return {
          remove() {
            set?.delete(listener);
          },
        };
      },
      _attach(video) {
        if (el === video) return;
        if (el) {
          el.removeEventListener("timeupdate", emitTimeUpdate);
          el.removeEventListener("loadedmetadata", onLoadedMetadata);
        }
        el = video;
        if (el) {
          el.loop = loop;
          el.addEventListener("timeupdate", emitTimeUpdate);
          el.addEventListener("loadedmetadata", onLoadedMetadata);
          if (el.readyState >= 1) {
            onLoadedMetadata();
          }
        }
      },
    };

    setupRef.current?.(api);
    return api;
  }, [src]);

  useEffect(() => {
    return () => {
      player.pause();
      player._attach(null);
    };
  }, [player]);

  return player;
}

export function VideoView({
  player,
  style,
  contentFit = "contain",
  nativeControls = true,
}: {
  player: WebVideoPlayer;
  style?: StyleProp<ViewStyle>;
  contentFit?: "contain" | "cover" | "fill";
  nativeControls?: boolean;
}) {
  const ref = useRef<HTMLVideoElement | null>(null);

  useEffect(() => {
    player._attach(ref.current);
    return () => {
      player._attach(null);
    };
  }, [player]);

  return (
    <View
      style={[
        {
          width: "100%",
          maxWidth: "100%",
          maxHeight: 380,
          backgroundColor: "#000",
          overflow: "hidden",
        },
        style,
        {
          width: "100%",
          maxWidth: "100%",
          maxHeight: 380,
        },
      ]}
    >
      <video
        ref={ref}
        src={player._src || undefined}
        controls={nativeControls}
        playsInline
        preload="metadata"
        style={{
          width: "100%",
          height: "100%",
          maxHeight: 380,
          objectFit: contentFit,
          display: "block",
          backgroundColor: "#000",
        }}
      />
    </View>
  );
}
