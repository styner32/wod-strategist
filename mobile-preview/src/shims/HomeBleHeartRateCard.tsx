import { TacticalTheme } from "@/constants/theme";
import { useLocale } from "@/features/i18n";
import React from "react";
import { StyleSheet, Text, View } from "react-native";
import { IconSymbol } from "./icon-symbol";

const T = TacticalTheme.light;

export function HomeBleHeartRateCard() {
  const locale = useLocale();
  const isKo = locale === "ko";

  return (
    <View style={styles.card} testID="home-ble-hr-preview-card">
      <View style={styles.headerRow}>
        <View style={styles.iconBox}>
          <IconSymbol
            name="dot.radiowaves.left.and.right"
            size={18}
            color={T.electricBlue}
          />
        </View>
        <View style={styles.textCol}>
          <Text style={styles.title}>
            {isKo ? "심박 센서 (BLE)" : "Heart Rate Sensor (BLE)"}
          </Text>
          <Text style={styles.subtitle}>
            {isKo
              ? "실시간 블루투스 연결은 네이티브 앱 전용입니다."
              : "Live Bluetooth pairing is available in the native app."}
          </Text>
        </View>
        <View style={styles.badge}>
          <Text style={styles.badgeText}>
            {isKo ? "프리뷰" : "PREVIEW"}
          </Text>
        </View>
      </View>
    </View>
  );
}

const styles = StyleSheet.create({
  card: {
    backgroundColor: T.surface,
    borderRadius: 16,
    padding: 14,
    borderWidth: 1,
    borderColor: T.border,
  },
  headerRow: {
    flexDirection: "row",
    alignItems: "center",
    gap: 10,
  },
  iconBox: {
    width: 36,
    height: 36,
    borderRadius: 10,
    backgroundColor: T.electricBlueBg,
    borderWidth: 1,
    borderColor: T.electricBlueBorder,
    alignItems: "center",
    justifyContent: "center",
  },
  textCol: {
    flex: 1,
  },
  title: {
    fontSize: 13,
    fontWeight: "800",
    color: T.ink,
  },
  subtitle: {
    fontSize: 11,
    color: T.inkMuted,
    marginTop: 2,
    lineHeight: 15,
  },
  badge: {
    paddingHorizontal: 8,
    paddingVertical: 3,
    borderRadius: 999,
    backgroundColor: T.surfaceMuted,
    borderWidth: 1,
    borderColor: T.border,
  },
  badgeText: {
    fontSize: 10,
    fontWeight: "800",
    color: T.inkMuted,
    letterSpacing: 0.4,
  },
});
