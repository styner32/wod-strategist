import React from "react";
import type { OpaqueColorValue, StyleProp, TextStyle } from "react-native";

const PATHS: Record<string, string> = {
  "house.fill": "M12 3l9 8h-3v9h-5v-6h-2v6H6v-9H3l9-8z",
  "bolt.fill": "M13 2L4 14h6l-1 8 9-12h-6l1-8z",
  "clock.fill": "M12 2a10 10 0 1 0 0 20 10 10 0 0 0 0-20zm1 11h5v-2h-4V6h-2v7h1z",
  "figure.flexibility": "M12 4a2 2 0 1 0 0 4 2 2 0 0 0 0-4zm-6 7h12v2h-4l2 7h-2.2l-1.8-6-1.8 6H8l2-7H6v-2z",
  "slider.horizontal.3": "M4 6h10v2H4V6zm12-1h2v4h-2V5zm2 1h2v2h-2V6zM4 11h4v2H4v-2zm6-1h2v4h-2v-4zm2 1h8v2h-8v-2zM4 16h12v2H4v-2zm14-1h2v4h-2v-4z",
  "person.fill": "M12 12a4 4 0 1 0 0-8 4 4 0 0 0 0 8zm0 2c-4.4 0-8 2.2-8 5v1h16v-1c0-2.8-3.6-5-8-5z",
  "person.2.fill": "M9 11a3.5 3.5 0 1 0 0-7 3.5 3.5 0 0 0 0 7zm7 0a3 3 0 1 0 0-6 3 3 0 0 0 0 6zM2 18c0-2.6 3.1-4.5 7-4.5s7 1.9 7 4.5v1H2v-1zm15 .5V19h5v-.8c0-2-2.2-3.5-5-3.9 1.2.8 2 2 2 3.2z",
  "chevron.down": "M6 9l6 6 6-6-1.4-1.4L12 12.2 7.4 7.6 6 9z",
  "chevron.up": "M6 15l6-6 6 6-1.4 1.4L12 11.8l-4.6 4.6L6 15z",
  "chevron.right": "M9 6l6 6-6 6-1.4-1.4L12.2 12 7.6 7.4 9 6z",
  "chevron.left": "M15 6l-6 6 6 6 1.4-1.4L11.8 12l4.6-4.6L15 6z",
  "arrow.right": "M5 11h10.2l-4.6-4.6L12 5l7 7-7 7-1.4-1.4 4.6-4.6H5v-2z",
  "camera.fill": "M9 4l-1.5 2H4a2 2 0 0 0-2 2v10a2 2 0 0 0 2 2h16a2 2 0 0 0 2-2V8a2 2 0 0 0-2-2h-3.5L15 4H9zm3 13a4 4 0 1 1 0-8 4 4 0 0 1 0 8z",
  "photo.fill": "M4 4h16a2 2 0 0 1 2 2v12a2 2 0 0 1-2 2H4a2 2 0 0 1-2-2V6a2 2 0 0 1 2-2zm1 13h14l-4.5-6-3.5 4.5-2.5-3L5 17z",
  "flame.fill": "M13.5 2s.8 3.2-1.5 5.4c-.7-.8-1-1.9-1-1.9S7 8.4 7 13a5 5 0 0 0 10 0c0-4.4-3.5-7.4-3.5-11z",
  "heart.fill": "M12 21s-7-4.4-9.3-8.6C.8 8.9 2.7 5 6.5 5c2.2 0 3.7 1.2 4.5 2.5C11.8 6.2 13.3 5 15.5 5c3.8 0 5.7 3.9 3.8 7.4C19 16.6 12 21 12 21z",
  "dot.radiowaves.left.and.right": "M17.7 7.7L12 2h-1v7.6L6.4 5 5 6.4 10.6 12 5 17.6 6.4 19 11 14.4V22h1l5.7-5.7L13.4 12l4.3-4.3zM13 5.8l1.9 1.9L13 9.6V5.8zm1.9 10.5L13 18.2v-3.8l1.9 1.9z",
  "checkmark": "M9 16.2L4.8 12l-1.4 1.4L9 19 21 7l-1.4-1.4L9 16.2z",
  "checkmark.circle.fill": "M12 2a10 10 0 1 0 0 20 10 10 0 0 0 0-20zm-1.4 14.2l-4-4 1.4-1.4 2.6 2.6 5.6-5.6 1.4 1.4-7 7z",
  "checkmark.shield.fill": "M12 2L4 5v6c0 5 3.4 9.7 8 11 4.6-1.3 8-6 8-11V5l-8-3zm-1.2 13.6L7.5 12.3l1.4-1.4 1.9 1.9 4.3-4.3 1.4 1.4-5.7 5.7z",
  "play.fill": "M8 5v14l11-7L8 5z",
  "play.circle.fill": "M12 2a10 10 0 1 0 0 20 10 10 0 0 0 0-20zm-2 14.5v-9l6 4.5-6 4.5z",
  "pause.fill": "M6 5h4v14H6V5zm8 0h4v14h-4V5z",
  "square.fill": "M6 6h12v12H6V6z",
  "magnifyingglass": "M10.5 3a7.5 7.5 0 1 0 4.6 13.4l4.2 4.2 1.4-1.4-4.2-4.2A7.5 7.5 0 0 0 10.5 3zm0 2a5.5 5.5 0 1 1 0 11 5.5 5.5 0 0 1 0-11z",
  "sparkles": "M12 2l2.1 5.9L20 10l-5.9 2.1L12 18l-2.1-5.9L4 10l5.9-2.1L12 2zm7 12l1 2.8L22.8 18 20 19l-1 2.8L18 19l-2.8-1 2.8-1.2L19 14z",
  "arrow.up.circle.fill": "M12 2a10 10 0 1 0 0 20 10 10 0 0 0 0-20zm1 10v5h-2v-5H8l4-4 4 4h-3z",
  "arrow.clockwise": "M17.6 6.4A8 8 0 1 0 19.8 14h-2.1A6 6 0 1 1 12 6c1.7 0 3.1.7 4.2 1.8L13 11h7V4l-2.4 2.4z",
  "trash": "M6 7h12v13a2 2 0 0 1-2 2H8a2 2 0 0 1-2-2V7zm3-4h6l1 1h4v2H4V4h4l1-1z",
  "dumbbell.fill": "M20 10v4h-2v2h-2v-3H8v3H6v-2H4v-4h2V8h2v3h8V8h2v2h2z",
  "waveform.path.ecg": "M3 12h4l2-5 3 10 2.5-6 1.5 1H21v2h-4.6l-.9-.6-2.8 6.6-3.1-10.2-1.2 3.2H3v-1z",
  "xmark.circle.fill": "M12 2a10 10 0 1 0 0 20 10 10 0 0 0 0-20zm4.7 13.3l-1.4 1.4L12 13.4l-3.3 3.3-1.4-1.4 3.3-3.3-3.3-3.3 1.4-1.4L12 10.6l3.3-3.3 1.4 1.4-3.3 3.3 3.3 3.3z",
  "bookmark.fill": "M6 3h12a1 1 0 0 1 1 1v17l-7-3-7 3V4a1 1 0 0 1 1-1z",
  "flag.fill": "M5 3h2v18H5V3zm3 1h10l-2 4 2 4H8V4z",
  "eye": "M12 5C6.5 5 2 9.5 1 12c1 2.5 5.5 7 11 7s10-4.5 11-7c-1-2.5-5.5-7-11-7zm0 11a4 4 0 1 1 0-8 4 4 0 0 1 0 8z",
  "viewfinder": "M4 8V4h4v2H6v2H4zm12-4h4v4h-2V6h-2V4zM4 16h2v2h2v2H4v-4zm14 0h2v4h-4v-2h2v-2zm-6-7a3 3 0 1 1 0 6 3 3 0 0 1 0-6z",
  "battery.100": "M16 6H4a2 2 0 0 0-2 2v8a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2v-2h2v-4h-2V8a2 2 0 0 0-2-2z",
  "battery.25": "M16 6H4a2 2 0 0 0-2 2v8a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2v-2h2v-4h-2V8a2 2 0 0 0-2-2zm0 10H4V8h12v8zM5 9h3v6H5V9z",
  "figure.run": "M13.5 5.5a2 2 0 1 0 0-4 2 2 0 0 0 0 4zM9.8 8.9L7 23h2.1l1.8-8 2.1 2v6h2v-7.5l-2.1-2 .6-3C14.8 12 16.8 13 19 13v-2c-1.9 0-3.5-1-4.3-2.4l-1-1.6a2 2 0 0 0-1.7-1c-.3 0-.5.1-.8.1L6 8.3V13h2V9.6l1.8-.7z",
  "plus.circle.fill": "M12 2a10 10 0 1 0 0 20 10 10 0 0 0 0-20zm1 11v4h-2v-4H7v-2h4V7h2v4h4v2h-4z",
  "paperplane.fill": "M2 21l21-9L2 3v7l15 2-15 2v7z",
};

export function IconSymbol({
  name,
  size = 24,
  color = "#0F172A",
  style,
}: {
  name: string;
  size?: number;
  color?: string | OpaqueColorValue;
  style?: StyleProp<TextStyle>;
  weight?: string;
}) {
  const d = PATHS[name] ?? "M12 4a8 8 0 1 0 0 16 8 8 0 0 0 0-16z";
  const fill = typeof color === "string" ? color : "#0F172A";
  return (
    <svg
      width={size}
      height={size}
      viewBox="0 0 24 24"
      fill={fill}
      aria-hidden="true"
      style={{ display: "inline-block", flexShrink: 0, ...(style as any) }}
    >
      <path d={d} />
    </svg>
  );
}
