import React from "react";
import { Image as RNImage, type ImageProps } from "react-native";

export function Image({
  contentFit,
  cachePolicy: _cachePolicy,
  source,
  style,
  ...rest
}: ImageProps & {
  contentFit?: "cover" | "contain" | "fill" | "none" | "scale-down";
  cachePolicy?: string;
}) {
  const resizeMode =
    contentFit === "contain"
      ? "contain"
      : contentFit === "fill"
        ? "stretch"
        : "cover";
  const normalizedSource =
    source && typeof source === "object" && "uri" in source
      ? { uri: source.uri }
      : source;
  return (
    <RNImage
      source={normalizedSource as any}
      resizeMode={resizeMode}
      style={style}
      {...rest}
    />
  );
}
