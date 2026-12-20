import { TacticalSkeletonList } from "@/components/ui/TacticalSkeleton";
import { TacticalTheme } from "@/constants/theme";
import { t, useLocale } from "@/features/i18n";
import { subscribeHistoryChanges } from "@/features/wod/archiveStates";
import {
  fetchAnalysisHistory,
  getCachedHistorySession,
  type AnalysisResult,
} from "@/features/wod/history";
import { resolveHistoryTitle } from "@/features/wod/historyPresentation";
import {
  HistorySessionDetail,
  type HistoryDetailTab,
} from "@/features/wod/ui/HistoryList";
import { useProfileId } from "@/store/useProfileStore";
import { router, useLocalSearchParams } from "expo-router";
import { StatusBar } from "expo-status-bar";
import React, { useCallback, useEffect, useState } from "react";
import {
  RefreshControl,
  ScrollView,
  StyleSheet,
  Text,
  TouchableOpacity,
  View,
} from "react-native";
import { SafeAreaView } from "react-native-safe-area-context";

const T = TacticalTheme.light;

function resolveInitialTab(raw?: string): HistoryDetailTab {
  if (raw === "confirm" || raw === "metrics") return raw;
  return "summary";
}

function formatHeaderDate(iso?: string | null): string {
  if (!iso) return "";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "";
  return d.toLocaleDateString(undefined, {
    month: "short",
    day: "numeric",
    weekday: "short",
  });
}

export default function HistorySessionDetailScreen() {
  useLocale();
  const { sessionId, tab } = useLocalSearchParams<{
    sessionId: string;
    tab?: string;
  }>();
  const profileId = useProfileId();
  const initialTab = resolveInitialTab(tab);

  const [item, setItem] = useState<AnalysisResult | undefined>(() =>
    profileId && sessionId
      ? getCachedHistorySession(profileId, sessionId)
      : undefined,
  );
  const [loading, setLoading] = useState<boolean>(() => !item);
  const [refreshing, setRefreshing] = useState(false);

  const loadSession = useCallback(
    async (isRefresh = false) => {
      if (!profileId || !sessionId) {
        setItem(undefined);
        setLoading(false);
        setRefreshing(false);
        return;
      }
      if (isRefresh) {
        setRefreshing(true);
      } else if (!getCachedHistorySession(profileId, sessionId)) {
        setLoading(true);
      }
      try {
        const items = await fetchAnalysisHistory(profileId, 100);
        const found = items.find((entry) => entry.session_id === sessionId);
        setItem(found);
      } catch {
        // Keep cached item if available on transient failure
      } finally {
        setLoading(false);
        setRefreshing(false);
      }
    },
    [profileId, sessionId],
  );

  useEffect(() => {
    if (profileId && sessionId) {
      const cached = getCachedHistorySession(profileId, sessionId);
      setItem(cached);
      setLoading(!cached);
    }
    void loadSession(false);
  }, [profileId, sessionId, loadSession]);

  useEffect(() => {
    const unsubscribe = subscribeHistoryChanges((pid) => {
      if (pid === profileId) {
        void loadSession(false);
      }
    });
    return unsubscribe;
  }, [profileId, loadSession]);

  const handleBack = useCallback(() => {
    if (router.canGoBack()) {
      router.back();
    } else {
      router.replace("/(tabs)/history");
    }
  }, []);

  const title = item ? resolveHistoryTitle(item) : t("history.detailTitle");
  const dateSubtitle = item
    ? formatHeaderDate(item.workout_at || item.created_at)
    : "";

  return (
    <SafeAreaView style={styles.container} edges={["top", "left", "right"]}>
      <StatusBar style="dark" />
      <View style={styles.header}>
        <TouchableOpacity
          testID="session-detail-back"
          accessibilityRole="button"
          style={styles.backBtn}
          onPress={handleBack}
        >
          <Text style={styles.backBtnText}>‹ {t("tabs.history")}</Text>
        </TouchableOpacity>
        <View style={styles.headerTitleCol}>
          <Text style={styles.headerTitle} numberOfLines={1}>
            {title}
          </Text>
          {dateSubtitle ? (
            <Text style={styles.headerSubtitle} numberOfLines={1}>
              {dateSubtitle}
            </Text>
          ) : null}
        </View>
        <View style={styles.headerSpacer} />
      </View>

      <ScrollView
        contentContainerStyle={styles.scrollContent}
        showsVerticalScrollIndicator={false}
        refreshControl={
          <RefreshControl
            refreshing={refreshing}
            onRefresh={() => void loadSession(true)}
            tintColor={T.electricBlue}
          />
        }
      >
        {loading && !item ? (
          <TacticalSkeletonList variant="detail" />
        ) : !item ? (
          <View style={styles.notFoundCard}>
            <Text style={styles.notFoundTitle}>
              {t("history.sessionNotFound")}
            </Text>
            <Text style={styles.notFoundDesc}>
              {t("history.sessionNotFoundDesc")}
            </Text>
            <TouchableOpacity
              accessibilityRole="button"
              style={styles.notFoundBtn}
              onPress={handleBack}
            >
              <Text style={styles.notFoundBtnText}>{t("common.back")}</Text>
            </TouchableOpacity>
          </View>
        ) : (
          <HistorySessionDetail
            item={item}
            initialTab={initialTab}
            onArchived={handleBack}
          />
        )}
      </ScrollView>
    </SafeAreaView>
  );
}

const styles = StyleSheet.create({
  container: {
    flex: 1,
    backgroundColor: T.canvas,
  },
  header: {
    minHeight: 52,
    flexDirection: "row",
    alignItems: "center",
    paddingHorizontal: 14,
    paddingVertical: 8,
    backgroundColor: T.surface,
    borderBottomWidth: 1,
    borderBottomColor: T.border,
    gap: 8,
  },
  backBtn: {
    minHeight: 44,
    minWidth: 64,
    justifyContent: "center",
    paddingRight: 8,
  },
  backBtnText: {
    fontSize: 15,
    fontWeight: "700",
    color: T.electricBlue,
  },
  headerTitleCol: {
    flex: 1,
    alignItems: "center",
  },
  headerTitle: {
    fontSize: 16,
    fontWeight: "800",
    color: T.ink,
  },
  headerSubtitle: {
    fontSize: 12,
    fontWeight: "600",
    color: T.inkSecondary,
    marginTop: 1,
  },
  headerSpacer: {
    minWidth: 64,
  },
  scrollContent: {
    paddingHorizontal: 16,
    paddingTop: 14,
    paddingBottom: 48,
  },
  notFoundCard: {
    backgroundColor: T.surface,
    borderRadius: 16,
    borderWidth: 1,
    borderColor: T.border,
    padding: 24,
    alignItems: "center",
    gap: 8,
  },
  notFoundTitle: {
    fontSize: 17,
    fontWeight: "800",
    color: T.ink,
  },
  notFoundDesc: {
    fontSize: 13,
    color: T.inkSecondary,
    textAlign: "center",
    lineHeight: 19,
  },
  notFoundBtn: {
    marginTop: 8,
    minHeight: 44,
    justifyContent: "center",
    paddingHorizontal: 18,
    borderRadius: 10,
    backgroundColor: T.volt,
    borderWidth: 1,
    borderColor: T.voltBorder,
  },
  notFoundBtnText: {
    fontSize: 13,
    fontWeight: "800",
    color: T.voltInk,
  },
});
