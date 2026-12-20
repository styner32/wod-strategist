import React from "react";
import { View } from "react-native";

export function SafeAreaProvider({ children }: { children?: React.ReactNode }) {
  return <View style={{ flex: 1 }}>{children}</View>;
}

export function SafeAreaView({
  children,
  style,
}: {
  children?: React.ReactNode;
  style?: any;
  edges?: string[];
}) {
  return <View style={[{ flex: 1 }, style]}>{children}</View>;
}

export function useSafeAreaInsets() {
  return { top: 0, right: 0, bottom: 0, left: 0 };
}
