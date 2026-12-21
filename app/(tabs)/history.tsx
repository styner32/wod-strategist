import React, { useCallback, useEffect, useRef, useState } from "react";
import {
  NativeScrollEvent,
  NativeSyntheticEvent,
  Pressable,
  RefreshControl,
  ScrollView,
  StyleSheet,
  Text,
  View,
} from "react-native";
import { SafeAreaView } from "react-native-safe-area-context";
import { StatusBar } from "expo-status-bar";
import { router, useLocalSearchParams } from "expo-router";

import { TacticalTheme } from "@/constants/theme";
import { t, useLocale } from "@/features/i18n";
import type { HistoryMissingFilter } from "@/features/wod/history";
import { HistoryList, useHistoryData } from "@/features/wod/ui/HistoryList";

const T = TacticalTheme.light;

const FILTER_OPTIONS: { value: HistoryMissingFilter | undefined; labelKey: string }[] = [
  { value: undefined, labelKey: "history.filterAll" },
  { value: "any", labelKey: "history.filterInputNeeded" },
  { value: "effort", labelKey: "history.filterEffortMissing" },
  { value: "performance", labelKey: "history.filterPerformanceMissing" },
];

export default function HistoryScreen() {
  useLocale();
  const { focusSessionId } = useLocalSearchParams<{ focusSessionId?: string }>();
  const [missingFilter, setMissingFilter] = useState<HistoryMissingFilter | undefined>(
    undefined,
  );
  const { data, loading, refreshing, onRefresh, onArchive } = useHistoryData({
    limit: focusSessionId ? 100 : undefined,
    missing: missingFilter,
  });

  const scrollViewRef = useRef<ScrollView>(null);
  const currentOffsetRef = useRef<number>(0);
  const lastRedirectedFocusRef = useRef<string | undefined>(undefined);

  useEffect(() => {
    if (!focusSessionId) {
      lastRedirectedFocusRef.current = undefined;
      return;
    }
    if (lastRedirectedFocusRef.current === focusSessionId) return;
    lastRedirectedFocusRef.current = focusSessionId;
    router.setParams?.({ focusSessionId: undefined });
    router.push({
      pathname: "/history/[sessionId]" as any,
      params: { sessionId: focusSessionId },
    });
  }, [focusSessionId]);

  const handleScroll = useCallback((event: NativeSyntheticEvent<NativeScrollEvent>) => {
    currentOffsetRef.current = event.nativeEvent.contentOffset.y;
  }, []);

  return (
    <SafeAreaView style={styles.container} edges={["top", "left", "right"]}>
      <StatusBar style="dark" />
      <ScrollView
        ref={scrollViewRef}
        contentContainerStyle={styles.scrollContent}
        showsVerticalScrollIndicator={false}
        onScroll={handleScroll}
        scrollEventThrottle={16}
        refreshControl={
          <RefreshControl
            refreshing={refreshing}
            onRefresh={onRefresh}
            tintColor={T.electricBlue}
          />
        }
      >
        <View style={styles.topBar}>
          <View style={styles.eyebrowRow}>
            <View style={styles.eyebrowDot} />
            <Text style={styles.eyebrowText}>{t("history.eyebrow")}</Text>
          </View>
          <View style={styles.titleRow}>
            <Text style={styles.title} numberOfLines={1}>
              {t("history.title")}
            </Text>
            <View style={styles.voltDot} />
          </View>
          <Text style={styles.subtitle}>{t("history.subtitle")}</Text>
        </View>

        <View style={styles.filterRow} accessibilityRole="tablist">
          {FILTER_OPTIONS.map((option) => {
            const active = missingFilter === option.value;
            return (
              <Pressable
                key={option.labelKey}
                accessibilityRole="tab"
                accessibilityState={{ selected: active }}
                onPress={() => setMissingFilter(option.value)}
                style={[styles.filterChip, active && styles.filterChipActive]}
              >
                <Text
                  style={[
                    styles.filterChipText,
                    active && styles.filterChipTextActive,
                  ]}
                >
                  {t(option.labelKey)}
                </Text>
              </Pressable>
            );
          })}
        </View>

        <HistoryList
          data={data}
          loading={loading}
          onRefresh={onRefresh}
          onArchive={onArchive}
          focusSessionId={focusSessionId}
          scrollViewRef={scrollViewRef}
          currentOffsetRef={currentOffsetRef}
          missingFilter={missingFilter}
          onClearMissingFilter={() => setMissingFilter(undefined)}
          variant="compact"
        />
      </ScrollView>
    </SafeAreaView>
  );
}

const styles = StyleSheet.create({
  container: {
    flex: 1,
    backgroundColor: T.canvas,
  },
  scrollContent: {
    paddingHorizontal: 18,
    paddingTop: 10,
    paddingBottom: 112,
  },
  topBar: {
    marginBottom: 12,
    gap: 2,
  },
  eyebrowRow: {
    flexDirection: "row",
    alignItems: "center",
    gap: 6,
    marginBottom: 2,
  },
  eyebrowDot: {
    width: 6,
    height: 6,
    borderRadius: 3,
    backgroundColor: T.electricBlue,
  },
  eyebrowText: {
    fontSize: 11,
    fontWeight: "800",
    letterSpacing: 1.0,
    color: T.electricBlue,
    textTransform: "uppercase",
    flexShrink: 1,
  },
  titleRow: {
    flexDirection: "row",
    alignItems: "center",
    gap: 6,
  },
  title: {
    fontSize: 24,
    fontWeight: "900",
    letterSpacing: -0.6,
    color: T.ink,
    flexShrink: 1,
  },
  voltDot: {
    width: 8,
    height: 8,
    borderRadius: 4,
    backgroundColor: T.volt,
    borderWidth: 1,
    borderColor: T.voltBorder,
  },
  subtitle: {
    fontSize: 13,
    fontWeight: "600",
    color: T.inkSecondary,
    marginTop: 2,
  },
  filterRow: {
    flexDirection: "row",
    flexWrap: "wrap",
    gap: 8,
    marginBottom: 14,
  },
  filterChip: {
    minHeight: 44,
    justifyContent: "center",
    paddingHorizontal: 13,
    paddingVertical: 8,
    borderRadius: 8,
    borderWidth: 1,
    borderColor: T.border,
    backgroundColor: T.surface,
  },
  filterChipActive: {
    borderWidth: 1.5,
    borderColor: T.ink,
    backgroundColor: T.volt,
  },
  filterChipText: {
    fontSize: 12,
    fontWeight: "700",
    color: T.inkSecondary,
    flexShrink: 1,
  },
  filterChipTextActive: {
    color: T.voltInk,
    fontWeight: "800",
  },
});
