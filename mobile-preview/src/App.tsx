import React, { useCallback, useEffect, useState } from "react";
import { ActivityIndicator, StyleSheet, Text, TouchableOpacity, View } from "react-native";
import { SafeAreaProvider } from "react-native-safe-area-context";

import TabLayout from "@/app/(tabs)/_layout";
import HistoryTab from "@/app/(tabs)/history";
import HomeTab from "@/app/(tabs)/index";
import ProfileTab from "@/app/(tabs)/profile";
import StretchesTab from "@/app/(tabs)/stretches";
import TrainTab from "@/app/(tabs)/train";
import HistorySessionDetailScreen from "@/app/history/[sessionId]";
import StretchDetailScreen from "@/app/stretch/[key]";
import WorkoutPlayerPage from "@/app/workout/player";
import { TacticalTheme } from "@/constants/theme";
import { useAuthStore } from "@/features/auth/useAuthStore";
import { setLanguage, useLocale } from "@/features/i18n";
import { useActiveProfile, useProfileStore } from "@/store/useProfileStore";
import { PreviewShell } from "./PreviewShell";
import {
  FocusContext,
  registerPreviewTabScreens,
  router,
  usePreviewRoute,
} from "./shims/expo-router";

registerPreviewTabScreens({
  index: HomeTab,
  train: TrainTab,
  history: HistoryTab,
  stretches: StretchesTab,
  profile: ProfileTab,
});

const T = TacticalTheme.light;

function applyInitialLanguageParam() {
  if (typeof window === "undefined") return;
  const lang = new URLSearchParams(window.location.search).get("lang");
  if (lang === "ko" || lang === "en") {
    setLanguage(lang);
  }
}

export function App() {
  useLocale();
  const route = usePreviewRoute();
  const activeProfile = useActiveProfile();
  const [bootState, setBootState] = useState<"loading" | "ready" | "error">("loading");
  const [bootError, setBootError] = useState<string>("");

  const bootstrap = useCallback(async () => {
    setBootState("loading");
    setBootError("");
    applyInitialLanguageParam();
    useAuthStore.setState({
      isReady: true,
      isLoggedIn: true,
      userId: 1,
      sessionExpiredDuringRecording: false,
    });
    try {
      await useProfileStore.getState().hydrate();
      const { profiles, activeProfileId, selectProfile } =
        useProfileStore.getState();
      if (profiles.length === 0) {
        setBootError("No preview profile returned from /mobile-preview/api/profiles.");
        setBootState("error");
        return;
      }
      if (
        activeProfileId === null ||
        !profiles.some((p) => p.id === activeProfileId)
      ) {
        selectProfile(profiles[0].id);
      }
      setBootState("ready");
    } catch (err) {
      setBootError(err instanceof Error ? err.message : "Failed to load preview data.");
      setBootState("error");
    }
  }, []);

  useEffect(() => {
    void bootstrap();
  }, [bootstrap]);

  const isPlayerRoute = route.pathname === "/workout/player";
  const isStretchDetail = route.pathname === "/stretch/[key]";
  const isHistoryDetail = route.pathname === "/history/[sessionId]";
  const isTabRoute = !isPlayerRoute && !isStretchDetail && !isHistoryDetail;

  let content: React.ReactNode;
  if (bootState === "loading") {
    content = (
      <View style={styles.center}>
        <ActivityIndicator size="large" color={T.electricBlue} />
        <Text style={styles.loadingText}>Loading preview profile…</Text>
      </View>
    );
  } else if (bootState === "error") {
    content = (
      <View style={styles.center}>
        <Text style={styles.errorTitle}>Preview data unavailable</Text>
        <Text style={styles.errorBody}>{bootError}</Text>
        <TouchableOpacity style={styles.retryBtn} onPress={() => void bootstrap()}>
          <Text style={styles.retryBtnText}>Retry</Text>
        </TouchableOpacity>
      </View>
    );
  } else {
    content = (
      <View style={styles.stackRoot}>
        <FocusContext.Provider value={isTabRoute}>
          <View style={[styles.tabLayer, !isTabRoute && styles.hiddenLayer]}>
            <TabLayout />
          </View>
        </FocusContext.Provider>

        {isHistoryDetail ? (
          <FocusContext.Provider value>
            <View style={styles.overlayScreen}>
              <HistorySessionDetailScreen />
            </View>
          </FocusContext.Provider>
        ) : null}

        {isStretchDetail ? (
          <FocusContext.Provider value>
            <View style={styles.overlayScreen}>
              <View style={styles.detailHeader}>
                <TouchableOpacity
                  style={styles.backBtn}
                  onPress={() => router.back()}
                >
                  <Text style={styles.backBtnText}>‹ Back</Text>
                </TouchableOpacity>
                <Text style={styles.detailHeaderTitle} numberOfLines={1}>
                  {route.params.name || "Stretch"}
                </Text>
                <View style={styles.headerSpacer} />
              </View>
              <View style={styles.flexOne}>
                <StretchDetailScreen />
              </View>
            </View>
          </FocusContext.Provider>
        ) : null}

        {isPlayerRoute ? (
          <FocusContext.Provider value>
            <View style={styles.overlayScreen}>
              <WorkoutPlayerPage />
            </View>
          </FocusContext.Provider>
        ) : null}
      </View>
    );
  }

  return (
    <SafeAreaProvider>
      <PreviewShell profileName={activeProfile?.name ?? null}>
        {content}
      </PreviewShell>
    </SafeAreaProvider>
  );
}

const styles = StyleSheet.create({
  stackRoot: {
    flex: 1,
    position: "relative",
    backgroundColor: T.canvas,
  },
  tabLayer: {
    flex: 1,
  },
  hiddenLayer: {
    display: "none",
  },
  overlayScreen: {
    position: "absolute",
    top: 0,
    left: 0,
    right: 0,
    bottom: 0,
    backgroundColor: T.canvas,
    zIndex: 80,
  },
  detailHeader: {
    flexDirection: "row",
    alignItems: "center",
    justifyContent: "space-between",
    paddingHorizontal: 14,
    paddingVertical: 10,
    backgroundColor: T.surface,
    borderBottomWidth: 1,
    borderBottomColor: T.border,
  },
  backBtn: {
    minWidth: 64,
    paddingVertical: 4,
  },
  backBtnText: {
    color: T.electricBlue,
    fontSize: 15,
    fontWeight: "700",
  },
  detailHeaderTitle: {
    flex: 1,
    textAlign: "center",
    fontSize: 15,
    fontWeight: "800",
    color: T.ink,
  },
  headerSpacer: {
    minWidth: 64,
  },
  flexOne: {
    flex: 1,
  },
  center: {
    flex: 1,
    alignItems: "center",
    justifyContent: "center",
    padding: 24,
    backgroundColor: T.canvas,
    gap: 10,
  },
  loadingText: {
    fontSize: 13,
    fontWeight: "600",
    color: T.inkMuted,
  },
  errorTitle: {
    fontSize: 17,
    fontWeight: "800",
    color: T.ink,
  },
  errorBody: {
    fontSize: 13,
    lineHeight: 19,
    color: T.inkSecondary,
    textAlign: "center",
  },
  retryBtn: {
    marginTop: 6,
    paddingHorizontal: 18,
    paddingVertical: 10,
    borderRadius: 10,
    backgroundColor: T.volt,
    borderWidth: 1,
    borderColor: T.voltBorder,
  },
  retryBtnText: {
    fontSize: 13,
    fontWeight: "800",
    color: T.voltInk,
  },
});
