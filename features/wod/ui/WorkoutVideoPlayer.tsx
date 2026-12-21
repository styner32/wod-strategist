import { t, useLocale } from "@/features/i18n";
import { useVideoPlayer, VideoView } from "expo-video";
import React, {
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
} from "react";
import {
  Animated,
  Dimensions,
  FlatList,
  ScrollView,
  StyleSheet,
  Text,
  TouchableOpacity,
  View,
} from "react-native";
import { useSafeAreaInsets } from "react-native-safe-area-context";

import {
  buildVideoFeedbackTimeline,
  filterVideoFeedbackItems,
  findActiveFeedbackIds,
  formatFeedbackTime,
  type ObservedOutcome,
  type VideoFeedbackFilter,
  type VideoFeedbackItem,
} from "../../../shared/videoFeedbackTimeline";
import type { ChunkAnalysisResult } from "../api";
import {
  getHighlightSeekTime,
  parseHighlightSegments,
  type HighlightObservationType,
  type HighlightSegment,
} from "../highlights";

export type { HighlightSegment } from "../highlights";

// ─────────────────────────────────────────
// Types
// ─────────────────────────────────────────

interface Props {
  videoUrl: string;
  videoKind?: "merged" | "hardsubbed" | "encoded";
  sessionLabel: string;
  chunks: ChunkAnalysisResult[];
  highlightSegments: unknown;
  isCached?: boolean;
  onClose: () => void;
  reviewInterval?: { start: number; end: number };
}

// ─────────────────────────────────────────
// Helpers
// ─────────────────────────────────────────

const OUTCOME_STYLE: Record<
  ObservedOutcome,
  { color: string; bgColor: string; borderColor: string; labelKey: string }
> = {
  good: {
    color: "#30D158",
    bgColor: "rgba(48,209,88,0.14)",
    borderColor: "rgba(48,209,88,0.5)",
    labelKey: "player.outcomeGood",
  },
  needs_work: {
    color: "#FF9F0A",
    bgColor: "rgba(255,159,10,0.14)",
    borderColor: "rgba(255,159,10,0.5)",
    labelKey: "player.outcomeNeedsWork",
  },
  fatigue: {
    color: "#FF453A",
    bgColor: "rgba(255,69,58,0.14)",
    borderColor: "rgba(255,69,58,0.5)",
    labelKey: "player.outcomeFatigue",
  },
};

const FILTER_OPTIONS: Array<{ id: VideoFeedbackFilter; labelKey: string }> = [
  { id: "all", labelKey: "player.filterAll" },
  { id: "realtime", labelKey: "player.filterRealtime" },
  { id: "observed", labelKey: "player.filterObserved" },
];

const HIGHLIGHT_TYPE_CONFIG: Record<
  string,
  { emoji: string; color: string; labelKey: string }
> = {
  best_form: { emoji: "🏆", color: "#30D158", labelKey: "player.bestForm" },
  worst_form: { emoji: "⚠️", color: "#FF9F0A", labelKey: "player.needsWork" },
  fatigue_point: { emoji: "🫁", color: "#FF453A", labelKey: "player.fatigue" },
  mixed_form: { emoji: "⚖️", color: "#BF5AF2", labelKey: "player.mixedForm" },
  key_moment: { emoji: "⭐", color: "#64D2FF", labelKey: "player.keyMoment" },
};

const HIGHLIGHT_OBSERVATION_CONFIG: Record<
  HighlightObservationType,
  { color: string; labelKey: string }
> = {
  positive_form: {
    color: "#30D158",
    labelKey: "player.observationPositiveForm",
  },
  form_issue: { color: "#FF9F0A", labelKey: "player.observationFormIssue" },
  fatigue_onset: {
    color: "#FF453A",
    labelKey: "player.observationFatigueOnset",
  },
  technique_event: {
    color: "#64D2FF",
    labelKey: "player.observationTechniqueEvent",
  },
};

const { width: SCREEN_WIDTH, height: SCREEN_HEIGHT } = Dimensions.get("window");
// Portrait video: use 9:16 aspect ratio but cap at ~50% screen height
// so guidance panel is always visible below
const VIDEO_HEIGHT = Math.min(SCREEN_WIDTH * (16 / 9), SCREEN_HEIGHT * 0.5);

// ─────────────────────────────────────────
// Component
// ─────────────────────────────────────────

export function WorkoutVideoPlayer({
  videoUrl,
  videoKind = "merged",
  sessionLabel,
  chunks,
  highlightSegments,
  isCached = false,
  onClose,
  reviewInterval,
}: Props) {
  const locale = useLocale();
  const insets = useSafeAreaInsets();
  const [currentTime, setCurrentTime] = useState(0);
  const [duration, setDuration] = useState(0);
  const [feedbackFilter, setFeedbackFilter] = useState<VideoFeedbackFilter>("all");
  const [showEmptyRealtime, setShowEmptyRealtime] = useState(false);
  const reviewEnd = useRef<number | undefined>(reviewInterval?.end);
  const reviewStarted = useRef(false);
  const [activeHighlight, setActiveHighlight] =
    useState<HighlightSegment | null>(null);
  const highlightFade = useRef(new Animated.Value(0)).current;
  const highlightTimer = useRef<ReturnType<typeof setTimeout> | null>(null);
  const normalizedHighlights = useMemo(
    () => parseHighlightSegments(highlightSegments),
    [highlightSegments],
  );
  const isOriginalVideo = videoKind === "merged";

  // Build unified realtime feedback + post-hoc outcome timeline on verified media offsets
  const timelineItems = useMemo(
    () => buildVideoFeedbackTimeline(chunks, normalizedHighlights, locale),
    [chunks, normalizedHighlights, locale],
  );
  const filteredTimelineItems = useMemo(
    () => filterVideoFeedbackItems(timelineItems, feedbackFilter, showEmptyRealtime),
    [timelineItems, feedbackFilter, showEmptyRealtime],
  );
  const activeIds = useMemo(
    () => findActiveFeedbackIds(filteredTimelineItems, currentTime),
    [filteredTimelineItems, currentTime],
  );
  const activeItems = useMemo(
    () => timelineItems.filter((item) => findActiveFeedbackIds(timelineItems, currentTime).has(item.id)),
    [timelineItems, currentTime],
  );
  const activeRealtime = activeItems.find((item) => item.source === "realtime" && item.hasContent);
  const activeObserved = activeItems.filter((item) => item.source === "observed");

  // Video player
  const player = useVideoPlayer(videoUrl, (p) => {
    p.loop = false;
    p.timeUpdateEventInterval = 0.25; // 4 updates per second
  });

  // Track playback position
  useEffect(() => {
    const sub = player.addListener("timeUpdate", (ev) => {
      setCurrentTime(ev.currentTime);
      if (reviewStarted.current && reviewEnd.current != null && ev.currentTime >= reviewEnd.current) {
        player.pause();
        reviewEnd.current = undefined;
      }
    });
    return () => sub.remove();
  }, [player]);

  // Track duration
  useEffect(() => {
    const sub = player.addListener("sourceLoad", (ev) => {
      setDuration(ev.duration);
      if (reviewInterval && !reviewStarted.current && reviewInterval.start < ev.duration) {
        reviewStarted.current = true;
        reviewEnd.current = Math.min(reviewInterval.end, ev.duration);
        player.currentTime = reviewInterval.start;
      }
    });
    return () => sub.remove();
  }, [player, reviewInterval?.start, reviewInterval?.end]);

  // Highlight overlay dismiss timer
  const showHighlightOverlay = useCallback(
    (hl: HighlightSegment) => {
      if (highlightTimer.current) clearTimeout(highlightTimer.current);
      setActiveHighlight(hl);
      Animated.timing(highlightFade, {
        toValue: 1,
        duration: 300,
        useNativeDriver: true,
      }).start();

      highlightTimer.current = setTimeout(() => {
        Animated.timing(highlightFade, {
          toValue: 0,
          duration: 500,
          useNativeDriver: true,
        }).start(() => setActiveHighlight(null));
      }, 4000);
    },
    [highlightFade],
  );

  // Jump to highlight
  const handleHighlightPress = useCallback(
    (hl: HighlightSegment) => {
      const targetSecs = getHighlightSeekTime(
        hl.startSeconds,
        duration,
        hl.version,
      );
      reviewEnd.current = undefined;
      player.currentTime = targetSecs;
      player.play();
      showHighlightOverlay(hl);
    },
    [duration, player, showHighlightOverlay],
  );

  // Cleanup
  useEffect(() => {
    return () => {
      if (highlightTimer.current) clearTimeout(highlightTimer.current);
    };
  }, []);

  const renderHighlightChip = useCallback(
    ({ item: hl }: { item: HighlightSegment }) => {
      const rawCfg = HIGHLIGHT_TYPE_CONFIG[hl.type] ?? {
        emoji: "🎯",
        color: "#A0A0A0",
        labelKey: hl.type,
      };
      const cfg = { ...rawCfg, label: t(rawCfg.labelKey) };
      const isActive =
        currentTime >= hl.startSeconds && currentTime <= hl.endSeconds;

      return (
        <TouchableOpacity
          style={[
            styles.highlightChip,
            { borderColor: cfg.color + "60" },
            isActive && {
              borderColor: cfg.color,
              backgroundColor: cfg.color + "25",
            },
          ]}
          onPress={() => handleHighlightPress(hl)}
          activeOpacity={0.7}
        >
          <Text style={styles.chipEmoji}>{cfg.emoji}</Text>
          <View style={styles.chipTextCol}>
            <Text
              style={[styles.chipLabel, { color: cfg.color }]}
              numberOfLines={1}
            >
              {hl.movement ? `${hl.movement}` : cfg.label}
            </Text>
            {hl.movement && <Text style={styles.chipType}>{cfg.label}</Text>}
            <Text style={styles.chipTime}>
              {hl.start} – {hl.end}
            </Text>
            {hl.type !== "key_moment" && hl.tags?.includes("key_moment") && (
              <View style={styles.chipTag}>
                <Text style={styles.chipTagText}>
                  ⭐ {t("player.keyMoment")}
                </Text>
              </View>
            )}
            {hl.reason && (
              <Text style={styles.chipReason} numberOfLines={2}>
                {hl.reason}
              </Text>
            )}
            {hl.observations && hl.observations.length > 0 && (
              <View style={styles.observationList}>
                {hl.observations.map((observation, observationIndex) => {
                  const observationConfig =
                    HIGHLIGHT_OBSERVATION_CONFIG[observation.type];
                  const confidence =
                    observation.confidence != null
                      ? ` · ${t("player.observationConfidence", {
                          value: Math.round(observation.confidence * 100),
                        })}`
                      : "";

                  return (
                    <View
                      key={`${observation.startSeconds}-${observation.endSeconds}-${observation.type}-${observationIndex}`}
                      style={styles.observationItem}
                    >
                      <Text
                        style={[
                          styles.observationLabel,
                          { color: observationConfig.color },
                        ]}
                        numberOfLines={1}
                      >
                        {t(observationConfig.labelKey)}
                        {confidence}
                      </Text>
                      <Text style={styles.observationTime}>
                        {observation.start} – {observation.end}
                      </Text>
                      {observation.reason && (
                        <Text
                          style={styles.observationReason}
                          numberOfLines={2}
                        >
                          {observation.reason}
                        </Text>
                      )}
                    </View>
                  );
                })}
              </View>
            )}
          </View>
        </TouchableOpacity>
      );
    },
    [currentTime, handleHighlightPress],
  );

  return (
    <View style={[styles.root, { paddingTop: insets.top }]}>
      {/* ── Header ── */}
      <View style={styles.header}>
        <TouchableOpacity onPress={onClose} hitSlop={12} style={styles.backBtn}>
          <Text style={styles.backText}>{t("player.backBtn")}</Text>
        </TouchableOpacity>
        <Text style={styles.headerTitle} numberOfLines={1}>
          {sessionLabel}
        </Text>
        <View style={styles.headerRight}>
          {isCached ? (
            <View style={styles.cachedBadge}>
              <Text style={styles.cachedBadgeText}>
                ⚡ {t("player.cachedOffline")}
              </Text>
            </View>
          ) : (
            <View style={styles.headerSpacer} />
          )}
        </View>
      </View>

      {/* ── Video ── */}
      <VideoView
        style={styles.video}
        player={player}
        contentFit="contain"
        nativeControls
      />

      {/* ── Highlight Overlay Card ── */}
      {activeHighlight && (
        <Animated.View
          style={[styles.highlightOverlay, { opacity: highlightFade }]}
        >
          <View style={styles.highlightOverlayInner}>
            <Text style={styles.highlightOverlayEmoji}>
              {HIGHLIGHT_TYPE_CONFIG[activeHighlight.type]?.emoji ?? "🎯"}
            </Text>
            <View style={styles.highlightOverlayTextCol}>
              <Text style={styles.highlightOverlayLabel}>
                {HIGHLIGHT_TYPE_CONFIG[activeHighlight.type]
                  ? t(HIGHLIGHT_TYPE_CONFIG[activeHighlight.type].labelKey)
                  : activeHighlight.type}
                {activeHighlight.movement
                  ? ` · ${activeHighlight.movement}`
                  : ""}
              </Text>
              <Text style={styles.highlightOverlayReason} numberOfLines={2}>
                {activeHighlight.reason ??
                  activeHighlight.observations?.[0]?.reason}
              </Text>
            </View>
          </View>
        </Animated.View>
      )}

      <ScrollView
        style={styles.bottomPanel}
        contentContainerStyle={[
          styles.bottomContent,
          { paddingBottom: insets.bottom + 20 },
        ]}
        showsVerticalScrollIndicator={false}
      >
        {/* ── Guidance Strip ── */}
        <View style={styles.guidanceSection}>
          <Text style={styles.sectionTitle}>
            {t("player.coachingGuidance")}
          </Text>
          {activeRealtime || activeObserved.length > 0 ? (
            <View style={styles.activeStripStack}>
              {activeRealtime && (
                <View style={styles.guidanceBubble}>
                  <View style={styles.badgeRow}>
                    <View style={styles.sourceRealtimeBadge}>
                      <Text style={styles.sourceRealtimeBadgeText}>
                        {t("player.sourceRealtime")}
                      </Text>
                    </View>
                    {activeRealtime.isContextual && (
                      <View style={styles.contextualBadge}>
                        <Text style={styles.contextualBadgeText}>
                          {t("player.contextualBadge")}
                        </Text>
                      </View>
                    )}
                    {activeRealtime.movement && (
                      <View style={styles.exerciseBadge}>
                        <Text style={styles.exerciseBadgeText}>
                          {activeRealtime.movement}
                        </Text>
                      </View>
                    )}
                  </View>
                  {activeRealtime.coachingText && (
                    <Text style={styles.guidanceText}>{activeRealtime.coachingText}</Text>
                  )}
                  {activeRealtime.captureAdvice && (
                    <View style={styles.captureAdviceBox}>
                      <Text style={styles.captureAdviceText}>
                        {t("player.captureAdviceLabel")}: {activeRealtime.captureAdvice}
                      </Text>
                    </View>
                  )}
                  <Text style={styles.guidanceTime}>
                    {formatFeedbackTime(activeRealtime.startSecs)} –{" "}
                    {formatFeedbackTime(activeRealtime.endSecs)}
                  </Text>
                </View>
              )}
              {activeObserved.map((item: VideoFeedbackItem) => {
                const outcomeCfg = item.outcome ? OUTCOME_STYLE[item.outcome] : undefined;
                return (
                  <View
                    key={`active-${item.id}`}
                    style={[
                      styles.observedStrip,
                      outcomeCfg && {
                        borderLeftColor: outcomeCfg.color,
                        backgroundColor: outcomeCfg.bgColor,
                      },
                    ]}
                  >
                    <View style={styles.badgeRow}>
                      {outcomeCfg && (
                        <Text style={[styles.observedBadgeText, { color: outcomeCfg.color }]}>
                          {t(outcomeCfg.labelKey)}
                        </Text>
                      )}
                      {item.movement && (
                        <Text style={styles.timelineCueExercise}>{item.movement}</Text>
                      )}
                    </View>
                    {item.observationText && (
                      <Text style={styles.guidanceText}>{item.observationText}</Text>
                    )}
                  </View>
                );
              })}
            </View>
          ) : (
            <View style={styles.guidanceBubbleEmpty}>
              <Text style={styles.guidanceEmptyText}>
                {timelineItems.length > 0
                  ? t("player.noGuidanceNow")
                  : t("player.noGuidanceSession")}
              </Text>
            </View>
          )}
        </View>

        {/* ── Highlights Section ── */}
        {normalizedHighlights.length > 0 && (
          <View style={styles.highlightsSection}>
            <Text style={styles.sectionTitle}>
              {t("player.highlightsSection")}
            </Text>
            <Text style={styles.sectionSubtitle}>
              {t("player.highlightsHint")}
            </Text>
            <FlatList
              data={normalizedHighlights}
              extraData={locale}
              keyExtractor={(_, i) => `hl-${i}`}
              renderItem={renderHighlightChip}
              horizontal
              showsHorizontalScrollIndicator={false}
              contentContainerStyle={styles.highlightList}
              scrollEnabled
            />
          </View>
        )}

        {/* ── Unified Realtime Feedback & Post-hoc Observations Timeline ── */}
        {timelineItems.length > 0 && (
          <View style={styles.timelineSection}>
            <Text style={styles.sectionTitle}>{t("player.realtimeObservedTitle")}</Text>

            <View style={styles.filterRow}>
              {FILTER_OPTIONS.map((opt) => {
                const selected = feedbackFilter === opt.id;
                return (
                  <TouchableOpacity
                    key={opt.id}
                    style={[styles.filterChip, selected && styles.filterChipActive]}
                    onPress={() => setFeedbackFilter(opt.id)}
                    activeOpacity={0.7}
                  >
                    <Text
                      style={[
                        styles.filterChipText,
                        selected && styles.filterChipTextActive,
                      ]}
                    >
                      {t(opt.labelKey)}
                    </Text>
                  </TouchableOpacity>
                );
              })}
              {feedbackFilter !== "observed" && (
                <TouchableOpacity
                  style={[
                    styles.filterChip,
                    showEmptyRealtime && styles.filterChipActive,
                  ]}
                  onPress={() => setShowEmptyRealtime((prev) => !prev)}
                  activeOpacity={0.7}
                >
                  <Text
                    style={[
                      styles.filterChipText,
                      showEmptyRealtime && styles.filterChipTextActive,
                    ]}
                  >
                    {t("player.showEmptyRealtime")}
                  </Text>
                </TouchableOpacity>
              )}
            </View>

            {!isOriginalVideo && (
              <Text style={styles.nonOriginalNotice}>
                {t("player.nonOriginalSeekNotice")}
              </Text>
            )}

            {filteredTimelineItems.length === 0 ? (
              <View style={styles.guidanceBubbleEmpty}>
                <Text style={styles.guidanceEmptyText}>
                  {t("player.noFilteredItems")}
                </Text>
              </View>
            ) : (
              filteredTimelineItems.map((item) => {
                const isActive = activeIds.has(item.id);
                const canSeekRow =
                  isOriginalVideo && item.isMapped && item.startSecs != null;
                const outcomeCfg =
                  item.source === "observed" && item.outcome
                    ? OUTCOME_STYLE[item.outcome]
                    : undefined;
                const timeText = item.isMapped
                  ? formatFeedbackTime(item.startSecs)
                  : t("player.unmappedTime");

                return (
                  <TouchableOpacity
                    key={item.id}
                    disabled={!canSeekRow}
                    style={[
                      styles.timelineCue,
                      isActive && styles.timelineCueActive,
                      isActive &&
                        outcomeCfg && {
                          backgroundColor: outcomeCfg.bgColor,
                          borderColor: outcomeCfg.borderColor,
                          borderWidth: 1,
                        },
                      !canSeekRow && styles.timelineCueDisabled,
                    ]}
                    onPress={() => {
                      if (!canSeekRow || item.startSecs == null) return;
                      reviewEnd.current = undefined;
                      player.currentTime = item.startSecs;
                      player.play();
                    }}
                    activeOpacity={0.7}
                  >
                    <Text
                      style={[
                        styles.timelineCueTime,
                        isActive && styles.timelineCueTimeActive,
                        isActive && outcomeCfg && { color: outcomeCfg.color },
                      ]}
                    >
                      {timeText}
                    </Text>
                    <View style={styles.timelineCueTextCol}>
                      <View style={styles.badgeRow}>
                        {item.source === "realtime" ? (
                          <View style={styles.sourceRealtimeBadge}>
                            <Text style={styles.sourceRealtimeBadgeText}>
                              {t("player.sourceRealtime")}
                            </Text>
                          </View>
                        ) : outcomeCfg ? (
                          <View
                            style={[
                              styles.observedBadge,
                              {
                                backgroundColor: outcomeCfg.bgColor,
                                borderColor: outcomeCfg.borderColor,
                              },
                            ]}
                          >
                            <Text
                              style={[
                                styles.observedBadgeText,
                                { color: outcomeCfg.color },
                              ]}
                            >
                              {t(outcomeCfg.labelKey)}
                            </Text>
                          </View>
                        ) : null}
                        {item.source === "realtime" && item.isContextual && (
                          <View style={styles.contextualBadge}>
                            <Text style={styles.contextualBadgeText}>
                              {t("player.contextualBadge")}
                            </Text>
                          </View>
                        )}
                        {item.movement && (
                          <Text style={styles.timelineCueExercise}>
                            {item.movement}
                          </Text>
                        )}
                        {item.source === "realtime" && item.heartRateBpm != null && (
                          <Text style={styles.hrBadgeText}>
                            ♥ {item.heartRateBpm}
                          </Text>
                        )}
                      </View>
                      {item.source === "realtime" ? (
                        <>
                          <Text
                            style={[
                              styles.timelineCueText,
                              isActive && styles.timelineCueTextActive,
                              !item.coachingText && styles.timelineEmptyText,
                            ]}
                          >
                            {item.coachingText ?? t("player.noRealtimeFeedback")}
                          </Text>
                          {item.captureAdvice && (
                            <View style={styles.captureAdviceBox}>
                              <Text style={styles.captureAdviceText}>
                                {t("player.captureAdviceLabel")}: {item.captureAdvice}
                              </Text>
                            </View>
                          )}
                        </>
                      ) : item.observationText ? (
                        <Text
                          style={[
                            styles.timelineCueText,
                            isActive && styles.timelineCueTextActive,
                          ]}
                        >
                          {item.observationText}
                        </Text>
                      ) : null}
                    </View>
                  </TouchableOpacity>
                );
              })
            )}
          </View>
        )}
      </ScrollView>
    </View>
  );
}

// ─────────────────────────────────────────
// Styles
// ─────────────────────────────────────────

const styles = StyleSheet.create({
  root: {
    flex: 1,
    backgroundColor: "#000",
  },

  // Header
  header: {
    flexDirection: "row",
    alignItems: "center",
    paddingHorizontal: 16,
    paddingVertical: 10,
  },
  backBtn: {
    paddingVertical: 4,
    paddingRight: 12,
  },
  backText: {
    fontSize: 16,
    fontWeight: "600",
    color: "#64D2FF",
  },
  headerTitle: {
    flex: 1,
    fontSize: 17,
    fontWeight: "700",
    color: "#FFF",
    textAlign: "center",
  },
  headerSpacer: {
    width: 60,
  },
  headerRight: {
    minWidth: 60,
    alignItems: "flex-end",
  },
  cachedBadge: {
    backgroundColor: "rgba(48, 209, 88, 0.15)",
    borderColor: "rgba(48, 209, 88, 0.3)",
    borderWidth: 1,
    borderRadius: 12,
    paddingHorizontal: 8,
    paddingVertical: 3,
  },
  cachedBadgeText: {
    color: "#30D158",
    fontSize: 11,
    fontWeight: "600",
  },

  // Video
  video: {
    width: SCREEN_WIDTH,
    height: VIDEO_HEIGHT,
    backgroundColor: "#111",
  },

  // Highlight overlay
  highlightOverlay: {
    position: "absolute",
    top: 56 + VIDEO_HEIGHT - 80,
    left: 16,
    right: 16,
    zIndex: 10,
  },
  highlightOverlayInner: {
    flexDirection: "row",
    alignItems: "center",
    gap: 10,
    backgroundColor: "rgba(0,0,0,0.85)",
    borderRadius: 14,
    padding: 14,
    borderWidth: 1,
    borderColor: "rgba(100,210,255,0.3)",
  },
  highlightOverlayEmoji: {
    fontSize: 28,
  },
  highlightOverlayTextCol: {
    flex: 1,
  },
  highlightOverlayLabel: {
    fontSize: 13,
    fontWeight: "700",
    color: "#64D2FF",
    marginBottom: 2,
  },
  highlightOverlayReason: {
    fontSize: 13,
    color: "#E0E0E0",
    lineHeight: 18,
  },

  // Bottom panel
  bottomPanel: {
    flex: 1,
  },
  bottomContent: {
    paddingTop: 16,
    paddingHorizontal: 16,
    gap: 20,
  },

  // Sections
  sectionTitle: {
    fontSize: 15,
    fontWeight: "700",
    color: "#FFF",
    marginBottom: 6,
  },
  sectionSubtitle: {
    fontSize: 12,
    color: "#888",
    marginBottom: 10,
  },

  // Guidance
  guidanceSection: {},
  guidanceBubble: {
    backgroundColor: "rgba(100,210,255,0.08)",
    borderRadius: 14,
    padding: 14,
    borderLeftWidth: 3,
    borderLeftColor: "#64D2FF",
  },
  exerciseBadge: {
    alignSelf: "flex-start",
    backgroundColor: "rgba(100,210,255,0.15)",
    borderRadius: 6,
    paddingHorizontal: 8,
    paddingVertical: 3,
    marginBottom: 8,
  },
  exerciseBadgeText: {
    fontSize: 11,
    fontWeight: "700",
    color: "#64D2FF",
  },
  guidanceText: {
    fontSize: 14,
    color: "#E8E8E8",
    lineHeight: 21,
  },
  guidanceTime: {
    fontSize: 11,
    color: "#888",
    marginTop: 8,
    textAlign: "right",
  },
  guidanceBubbleEmpty: {
    backgroundColor: "rgba(255,255,255,0.04)",
    borderRadius: 14,
    padding: 14,
  },
  guidanceEmptyText: {
    fontSize: 13,
    color: "#666",
    fontStyle: "italic",
  },

  // Highlights
  highlightsSection: {},
  highlightList: {
    gap: 10,
    paddingRight: 16,
  },
  highlightChip: {
    flexDirection: "row",
    alignItems: "flex-start",
    gap: 8,
    backgroundColor: "rgba(255,255,255,0.05)",
    borderRadius: 12,
    borderWidth: 1,
    paddingHorizontal: 12,
    paddingVertical: 10,
    minWidth: 220,
    maxWidth: 300,
  },
  chipEmoji: {
    fontSize: 20,
  },
  chipTextCol: {
    flex: 1,
  },
  chipLabel: {
    fontSize: 12,
    fontWeight: "700",
  },
  chipType: {
    fontSize: 10,
    color: "#888",
    marginTop: 1,
  },
  chipTime: {
    fontSize: 11,
    color: "#888",
    marginTop: 2,
  },
  chipTag: {
    alignSelf: "flex-start",
    borderRadius: 999,
    backgroundColor: "rgba(100,210,255,0.12)",
    paddingHorizontal: 7,
    paddingVertical: 2,
    marginTop: 6,
  },
  chipTagText: {
    fontSize: 10,
    fontWeight: "700",
    color: "#64D2FF",
  },
  chipReason: {
    fontSize: 11,
    lineHeight: 16,
    color: "#C8C8C8",
    marginTop: 6,
  },
  observationList: {
    gap: 5,
    marginTop: 8,
    paddingTop: 7,
    borderTopWidth: StyleSheet.hairlineWidth,
    borderTopColor: "rgba(255,255,255,0.16)",
  },
  observationItem: {
    borderRadius: 7,
    backgroundColor: "rgba(255,255,255,0.04)",
    paddingHorizontal: 7,
    paddingVertical: 6,
  },
  observationLabel: {
    fontSize: 10,
    fontWeight: "700",
  },
  observationTime: {
    fontSize: 10,
    color: "#888",
    marginTop: 1,
  },
  observationReason: {
    fontSize: 10,
    lineHeight: 14,
    color: "#B8B8B8",
    marginTop: 3,
  },

  // Timeline
  timelineSection: {},
  timelineCue: {
    flexDirection: "row",
    gap: 12,
    paddingVertical: 10,
    paddingHorizontal: 10,
    borderRadius: 10,
    marginBottom: 4,
  },
  timelineCueActive: {
    backgroundColor: "rgba(100,210,255,0.1)",
  },
  timelineCueTime: {
    fontSize: 12,
    fontWeight: "600",
    color: "#888",
    width: 44,
    paddingTop: 2,
  },
  timelineCueTimeActive: {
    color: "#64D2FF",
  },
  timelineCueTextCol: {
    flex: 1,
  },
  timelineCueExercise: {
    fontSize: 11,
    fontWeight: "700",
    color: "#BF5AF2",
    marginBottom: 3,
  },
  timelineCueText: {
    fontSize: 13,
    color: "#B0B0B0",
    lineHeight: 19,
  },
  timelineCueTextActive: {
    color: "#E8E8E8",
  },
  timelineCueDisabled: {
    opacity: 0.72,
  },
  timelineEmptyText: {
    color: "#666",
    fontStyle: "italic",
  },
  activeStripStack: {
    gap: 8,
  },
  observedStrip: {
    backgroundColor: "rgba(255,255,255,0.06)",
    borderRadius: 12,
    padding: 12,
    borderLeftWidth: 3,
    borderLeftColor: "#30D158",
    gap: 6,
  },
  badgeRow: {
    flexDirection: "row",
    flexWrap: "wrap",
    alignItems: "center",
    gap: 6,
    marginBottom: 4,
  },
  sourceRealtimeBadge: {
    backgroundColor: "rgba(100,210,255,0.16)",
    borderColor: "rgba(100,210,255,0.45)",
    borderWidth: 1,
    borderRadius: 6,
    paddingHorizontal: 6,
    paddingVertical: 2,
  },
  sourceRealtimeBadgeText: {
    fontSize: 10,
    fontWeight: "700",
    color: "#64D2FF",
  },
  contextualBadge: {
    backgroundColor: "rgba(255,255,255,0.08)",
    borderColor: "rgba(255,255,255,0.18)",
    borderWidth: 1,
    borderRadius: 6,
    paddingHorizontal: 6,
    paddingVertical: 2,
  },
  contextualBadgeText: {
    fontSize: 10,
    fontWeight: "600",
    color: "#D0D0D0",
  },
  observedBadge: {
    borderWidth: 1,
    borderRadius: 6,
    paddingHorizontal: 6,
    paddingVertical: 2,
  },
  observedBadgeText: {
    fontSize: 10,
    fontWeight: "700",
  },
  hrBadgeText: {
    fontSize: 10,
    fontWeight: "600",
    color: "#A0A0A0",
  },
  captureAdviceBox: {
    marginTop: 6,
    borderRadius: 6,
    borderWidth: 1,
    borderColor: "rgba(255,159,10,0.35)",
    backgroundColor: "rgba(255,159,10,0.1)",
    paddingHorizontal: 8,
    paddingVertical: 4,
  },
  captureAdviceText: {
    fontSize: 11,
    color: "#FF9F0A",
  },
  filterRow: {
    flexDirection: "row",
    flexWrap: "wrap",
    gap: 8,
    marginBottom: 10,
  },
  filterChip: {
    borderRadius: 8,
    borderWidth: 1,
    borderColor: "rgba(255,255,255,0.18)",
    backgroundColor: "rgba(255,255,255,0.04)",
    paddingHorizontal: 10,
    paddingVertical: 6,
  },
  filterChipActive: {
    borderColor: "rgba(100,210,255,0.5)",
    backgroundColor: "rgba(100,210,255,0.15)",
  },
  filterChipText: {
    fontSize: 12,
    fontWeight: "600",
    color: "#A0A0A0",
  },
  filterChipTextActive: {
    color: "#64D2FF",
  },
  nonOriginalNotice: {
    fontSize: 12,
    color: "#FF9F0A",
    backgroundColor: "rgba(255,159,10,0.1)",
    borderColor: "rgba(255,159,10,0.3)",
    borderWidth: 1,
    borderRadius: 8,
    paddingHorizontal: 10,
    paddingVertical: 6,
    marginBottom: 10,
  },
});
