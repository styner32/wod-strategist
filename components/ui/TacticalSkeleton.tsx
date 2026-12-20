import { useReduceMotionEnabled } from "@/constants/motion";
import { TacticalTheme } from "@/constants/theme";
import React, { useEffect, useRef } from "react";
import {
  Animated,
  StyleSheet,
  View,
  type StyleProp,
  type ViewStyle,
} from "react-native";

const T = TacticalTheme.light;

export function SkeletonBar({
  width = "100%",
  height = 12,
  borderRadius = 6,
  style,
}: {
  width?: number | `${number}%`;
  height?: number;
  borderRadius?: number;
  style?: StyleProp<ViewStyle>;
}) {
  const reduceMotion = useReduceMotionEnabled();
  const opacity = useRef(new Animated.Value(reduceMotion ? 0.7 : 0.45)).current;

  useEffect(() => {
    if (reduceMotion) {
      opacity.setValue(0.7);
      return;
    }
    const loop = Animated.loop(
      Animated.sequence([
        Animated.timing(opacity, {
          toValue: 0.9,
          duration: 700,
          useNativeDriver: true,
        }),
        Animated.timing(opacity, {
          toValue: 0.45,
          duration: 700,
          useNativeDriver: true,
        }),
      ]),
    );
    loop.start();
    return () => {
      loop.stop();
    };
  }, [opacity, reduceMotion]);

  return (
    <Animated.View
      style={[
        styles.bar,
        {
          width,
          height,
          borderRadius,
          opacity,
        },
        style,
      ]}
    />
  );
}

export function TacticalSkeletonList({
  variant,
  count = 3,
}: {
  variant: "history" | "stretch" | "readiness" | "detail";
  count?: number;
}) {
  if (variant === "readiness") {
    return (
      <View style={styles.readinessWrap}>
        <SkeletonBar width="100%" height={8} borderRadius={4} />
        <SkeletonBar width="78%" height={12} />
        <SkeletonBar width="54%" height={12} />
      </View>
    );
  }

  if (variant === "detail") {
    return (
      <View style={styles.stack} testID="skeleton-detail">
        <View style={styles.card}>
          <View style={styles.rowBetween}>
            <SkeletonBar width="42%" height={14} />
            <SkeletonBar width={64} height={28} borderRadius={8} />
          </View>
          <SkeletonBar width="100%" height={10} borderRadius={5} />
          <SkeletonBar width="86%" height={14} />
          <SkeletonBar width="60%" height={14} />
          <View style={styles.row}>
            <SkeletonBar width="48%" height={44} borderRadius={10} />
            <SkeletonBar width="48%" height={44} borderRadius={10} />
          </View>
        </View>
        <SkeletonBar width="100%" height={48} borderRadius={12} />
        <View style={styles.card}>
          <SkeletonBar width="50%" height={16} />
          <SkeletonBar width="100%" height={12} />
          <SkeletonBar width="92%" height={12} />
          <SkeletonBar width="76%" height={12} />
        </View>
      </View>
    );
  }

  const items = Array.from({ length: count }, (_, idx) => idx);

  if (variant === "stretch") {
    return (
      <View style={styles.stack} testID="skeleton-stretch">
        {items.map((idx) => (
          <View key={idx} style={styles.stretchCard}>
            <SkeletonBar width={76} height={76} borderRadius={12} />
            <View style={styles.stretchBody}>
              <SkeletonBar width="68%" height={16} />
              <View style={styles.row}>
                <SkeletonBar width={68} height={22} borderRadius={6} />
                <SkeletonBar width={52} height={22} borderRadius={6} />
              </View>
              <SkeletonBar width="90%" height={12} />
            </View>
          </View>
        ))}
      </View>
    );
  }

  return (
    <View style={styles.stack} testID="skeleton-history">
      {items.map((idx) => (
        <View key={idx} style={styles.card}>
          <View style={styles.rowBetween}>
            <View style={styles.historyTitleCol}>
              <SkeletonBar width="70%" height={16} />
              <SkeletonBar width="38%" height={12} />
            </View>
            <SkeletonBar width={50} height={36} borderRadius={10} />
          </View>
          <View style={styles.row}>
            <SkeletonBar width={96} height={24} borderRadius={6} />
            <SkeletonBar width={82} height={24} borderRadius={6} />
          </View>
          <SkeletonBar width="100%" height={40} borderRadius={10} />
        </View>
      ))}
    </View>
  );
}

const styles = StyleSheet.create({
  bar: {
    backgroundColor: T.surfaceContainer,
  },
  stack: {
    gap: 12,
  },
  readinessWrap: {
    marginTop: 10,
    gap: 8,
  },
  card: {
    backgroundColor: T.surface,
    borderRadius: 16,
    borderWidth: 1,
    borderColor: T.border,
    padding: 16,
    gap: 12,
  },
  stretchCard: {
    backgroundColor: T.surface,
    borderRadius: 16,
    borderWidth: 1,
    borderColor: T.border,
    padding: 12,
    flexDirection: "row",
    gap: 12,
    alignItems: "center",
  },
  stretchBody: {
    flex: 1,
    gap: 8,
  },
  historyTitleCol: {
    flex: 1,
    gap: 6,
  },
  rowBetween: {
    flexDirection: "row",
    alignItems: "center",
    justifyContent: "space-between",
    gap: 12,
  },
  row: {
    flexDirection: "row",
    alignItems: "center",
    gap: 8,
  },
});
