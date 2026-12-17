import React, { memo, useState } from "react";
import { StyleSheet, Text, TouchableOpacity, View } from "react-native";
import { IconSymbol } from "@/components/ui/icon-symbol";
import { t, useLocale } from "@/features/i18n";
import { progressTime } from "../../../shared/workoutProgress";
import type { LiveFeedbackItem } from "../liveFeedback";

const RECENT_COUNT = 3;
const PAGE_SIZE = 10;

type Props = {
  items: LiveFeedbackItem[];
  captureAdvice: string | null;
  onShowLatest: () => void;
};

export const LiveFeedbackList = memo(function LiveFeedbackList({ items, captureAdvice, onShowLatest }: Props) {
  useLocale();
  // Freeze the rows while reading older cues. Late arrivals and text revisions
  // can otherwise move the current paragraph in the parent telemetry ScrollView.
  const [history, setHistory] = useState<{ rows: LiveFeedbackItem[]; limit: number } | null>(null);
  const rows = history?.rows ?? items;
  const limit = history?.limit ?? RECENT_COUNT;
  const older = Math.min(PAGE_SIZE, rows.length - limit);
  const newCount = items.length - rows.length;

  const advice = captureAdvice && (
    <View style={styles.adviceRow}>
      <IconSymbol name="camera.fill" size={14} color="#FFD28A" />
      <Text style={styles.adviceText}>{t("activity.camera")}: {captureAdvice}</Text>
    </View>
  );

  return (
    <>
      {!history && advice}
      {rows.length > 0 ? (
        <Text style={styles.caption}>{t("overlay.feedback.captureTime")}</Text>
      ) : !advice && (
        <Text style={styles.caption}>{t("overlay.feedback.empty")}</Text>
      )}
      {rows.slice(0, limit).map((item, index) => (
        <View key={item.id} style={[styles.row, index > 0 && styles.divider]}>
          <View style={styles.metadata}>
            <Text style={[styles.time, index === 0 && !history && styles.latest]}>
              {progressTime(item.startSecs)}–{progressTime(item.endSecs)}
            </Text>
            {!!item.exerciseType && <Text style={styles.exercise}>{item.exerciseType}</Text>}
          </View>
          <Text style={styles.cue}>{item.text}</Text>
        </View>
      ))}
      {older > 0 && (
        <TouchableOpacity accessibilityRole="button" style={styles.button}
          onPress={() => setHistory({ rows, limit: limit + older })}>
          <Text style={styles.action}>{t("overlay.feedback.showOlder", { count: older })}</Text>
        </TouchableOpacity>
      )}
      {history && (
        <TouchableOpacity accessibilityRole="button" style={styles.button}
          onPress={() => { setHistory(null); onShowLatest(); }}>
          <Text style={styles.action}>
            {newCount > 0 ? t("overlay.feedback.showNew", { count: newCount }) : t("overlay.feedback.showLatest")}
          </Text>
        </TouchableOpacity>
      )}
      {history && advice}
    </>
  );
});

const styles = StyleSheet.create({
  caption: { color: "#94A3B8", fontSize: 11, lineHeight: 16 },
  row: { gap: 4 },
  divider: { paddingTop: 8, borderTopWidth: 1, borderTopColor: "rgba(255, 255, 255, 0.08)" },
  metadata: { flexDirection: "row", flexWrap: "wrap", alignItems: "center", columnGap: 8, rowGap: 2 },
  time: { color: "#94A3B8", fontSize: 12, fontWeight: "700", fontVariant: ["tabular-nums"] },
  latest: { color: "#30D158" },
  exercise: { color: "#CBD5E1", fontSize: 12, fontWeight: "700", flexShrink: 1 },
  cue: { color: "#E2E8F0", fontSize: 14, lineHeight: 20 },
  button: {
    minHeight: 40, justifyContent: "center", alignItems: "center", paddingHorizontal: 8,
    borderRadius: 10, backgroundColor: "rgba(0, 240, 255, 0.08)",
  },
  action: { color: "#00F0FF", fontSize: 13, fontWeight: "600", textAlign: "center" },
  adviceRow: {
    flexDirection: "row", alignItems: "center", gap: 6,
    backgroundColor: "rgba(255, 210, 138, 0.08)", padding: 8, borderRadius: 8,
  },
  adviceText: { color: "#FFD28A", fontSize: 12, fontWeight: "600", flex: 1 },
});
