import React, { useEffect, useMemo, useRef, useState } from "react";
import {
  ActivityIndicator,
  Alert,
  Pressable,
  StyleSheet,
  Text,
  TextInput,
  View,
} from "react-native";
import { TacticalTheme } from "@/constants/theme";
import { t, useLocale } from "@/features/i18n";
import { confirmPerformanceRecords, getPerformanceBenchmarks, getWorkoutProgress } from "../api";
import type { HistoryInputStatus } from "../history";
import {
  confirmedPerformanceInput,
  findCoveringConfirmedRecord,
  isDisplayableProgressGap,
  normalizePerformanceOutcome,
  observedReps,
  performanceDraft,
  performanceSelectionCovered,
  progressTime,
  rememberedMovementDefaults,
  restSelectionCovered,
  timelineProgressIntervals,
  type MovementDraftDefaults,
  type PerformanceBenchmarksResponse,
  type PerformanceDraft,
  type PerformanceOutcome,
  type PerformanceRecord,
  type WorkoutProgress,
  type WorkoutProgressInterval,
  type WorkoutProgressResponse,
} from "../../../shared/workoutProgress";
import { buildBatchConfirmableRecords } from "../../../shared/workoutProgressBatch";

const T = TacticalTheme.light;

const label = (key: string, values?: Record<string, unknown>) => t(`workoutProgress.${key}`, values);
const loadLabel = (record: { load?: PerformanceRecord["load"] }) => record.load ? `${record.load.value} ${record.load.unit} · ${label(record.load.basis)}` : label("none");
function formatRecordSummary(record: PerformanceRecord): string {
  const outcome = normalizePerformanceOutcome(record.outcome);
  const duration = (record.elapsed_seconds ?? (record.end_secs - record.start_secs)).toFixed(1);
  if (outcome === "rest") return label("recordSummaryRest", { duration });
  if (outcome === "incomplete") return label("recordSummaryIncomplete", { load: loadLabel(record), duration });
  if (record.reps == null) return label("recordSummaryNoCount", { load: loadLabel(record), duration });
  return label("recordSummary", { count: record.reps, load: loadLabel(record), duration });
}

function RestCycleComparisons({ record }: { record: PerformanceRecord }) {
  if (record.status !== "confirmed") return null;
  const seconds = (value: number | null) => value == null || !Number.isFinite(value) ? label("unknown") : label("restSeconds", { value: value.toFixed(2) });
  return <>{(record.rest_comparisons ?? []).map((rest, i) => <Text key={i} style={styles.text}>
    {label("restCycles")} · {progressTime(rest.rest_start_secs)}–{progressTime(rest.rest_end_secs)} · {label("restCycleSummary", { duration: seconds(rest.rest_elapsed_seconds), before: seconds(rest.before_median_cycle_seconds), after: seconds(rest.after_median_cycle_seconds) })} · {label("restCycleChange", { value: rest.cycle_change_percent == null || !Number.isFinite(rest.cycle_change_percent) ? label("unknown") : `${rest.cycle_change_percent >= 0 ? "+" : ""}${rest.cycle_change_percent.toFixed(1)}%` })}
  </Text>)}</>;
}

function ObservationEvidence({ interval }: { interval: WorkoutProgressInterval }) {
  const [visible, setVisible] = useState(false);
  const groups = [["form", interval.form_observations], ["rom", interval.rom_observations], ["pace", interval.pace_observations]] as const;
  return <View style={styles.gap}><Pressable accessibilityRole="button" accessibilityState={{ expanded: visible }} onPress={() => setVisible(v => !v)} style={styles.evidenceToggle}><Text style={styles.text}>{label("evidence")} · {visible ? "−" : "+"}</Text></Pressable>{visible && <>
    {(interval.rep_events ?? []).map((event, i) => <Text key={`rep:${i}`} style={styles.text}>{progressTime(event.start_secs)}–{progressTime(event.end_secs)} · {label(event.complete ? "completeCycle" : "incompleteCycle")} · {event.evidence}</Text>)}
    {groups.flatMap(([kind, observations]) => (observations ?? []).map((o, i) => <Text key={`${kind}:${i}`} style={styles.text}>{label(kind)} · {progressTime(o.start_secs)}–{progressTime(o.end_secs)} · {o.evidence}</Text>))}
    {!(interval.rep_events?.length || groups.some(([, observations]) => observations?.length)) && <Text style={styles.text}>{label("unknown")}</Text>}
  </>}</View>;
}

function RecordEditor({ interval, progress, record, initialDraft, movementDefaults, onDraftChange, saving, onSave, onClose, onReviewVideo }: {
  interval: WorkoutProgressInterval; record?: PerformanceRecord;
  initialDraft?: PerformanceDraft; movementDefaults?: MovementDraftDefaults; onDraftChange?: (draft: PerformanceDraft) => void;
  saving: boolean;
  progress: WorkoutProgress; onReviewVideo?: (start: number, end: number) => void;
  onSave: (draft: PerformanceDraft, advance?: boolean) => void; onClose: () => void;
}) {
  const [draft, setDraft] = useState(() => initialDraft ?? performanceDraft(interval, record, null, movementDefaults));
  const update = <K extends keyof PerformanceDraft>(key: K, value: PerformanceDraft[K]) =>
    setDraft(d => {
      const next = { ...d, [key]: value, reviewed: key === "reviewed" ? Boolean(value) : false };
      onDraftChange?.(next);
      return next;
    });
  const outcome = normalizePerformanceOutcome(draft.outcome);
  const aiReps = observedReps(interval);
  const stepReps = (delta: number) => {
    const parsed = parseInt(draft.reps, 10);
    const base = Number.isFinite(parsed) ? parsed : aiReps ?? 0;
    update("reps", String(Math.max(0, base + delta)));
  };
  const field = (key: "start" | "end" | "reps" | "weight", title: string) => <View style={styles.field}>
    <Text style={styles.text}>{label(title)}</Text>
    <TextInput accessibilityLabel={label(title)} keyboardType="decimal-pad" placeholder={key === "reps" ? label("repsOptionalPlaceholder") : undefined} placeholderTextColor={T.inkMuted} value={draft[key]} editable={!saving} onChangeText={v => update(key, v)} style={styles.input} />
  </View>;
  const repsField = () => <View style={styles.repsFieldWrap}>
    <Text style={styles.text}>{label("reps")}</Text>
    <View style={styles.repsStepperRow}>
      <Pressable
        testID="reps-stepper-minus"
        accessibilityRole="button"
        accessibilityLabel={label("decreaseReps")}
        disabled={saving}
        onPress={() => stepReps(-1)}
        style={[styles.stepperBtn, saving && styles.disabled]}
      >
        <Text style={styles.stepperBtnText}>−</Text>
      </Pressable>
      <TextInput
        accessibilityLabel={label("reps")}
        keyboardType="decimal-pad"
        placeholder={label("repsOptionalPlaceholder")}
        placeholderTextColor={T.inkMuted}
        value={draft.reps}
        editable={!saving}
        onChangeText={v => update("reps", v)}
        style={[styles.input, styles.repsInput]}
      />
      <Pressable
        testID="reps-stepper-plus"
        accessibilityRole="button"
        accessibilityLabel={label("increaseReps")}
        disabled={saving}
        onPress={() => stepReps(1)}
        style={[styles.stepperBtn, saving && styles.disabled]}
      >
        <Text style={styles.stepperBtnText}>+</Text>
      </Pressable>
    </View>
    {aiReps != null && draft.reps !== String(aiReps) && (
      <Pressable
        testID="use-ai-reps-btn"
        accessibilityRole="button"
        disabled={saving}
        onPress={() => update("reps", String(aiReps))}
        style={[styles.aiCountShortcut, saving && styles.disabled]}
      >
        <Text style={styles.aiCountShortcutText}>
          {label("useAiCount", { count: aiReps })}
        </Text>
      </Pressable>
    )}
  </View>;
  function choices<K extends keyof PerformanceDraft>(key: K, values: PerformanceDraft[K][], title: string) {
    return <View style={styles.gap}><Text style={styles.text}>{label(title)}</Text><View style={styles.row}>{values.map(v => <Pressable accessibilityRole="button" accessibilityState={{ selected: draft[key] === v }} disabled={saving} key={String(v)} onPress={() => update(key, v)} style={[styles.button, draft[key] === v && styles.selected]}><Text style={styles.text}>{key === "unit" ? String(v) : label(String(v))}</Text></Pressable>)}</View></View>;
  }
  const outcomeChoices: { value: PerformanceOutcome; labelKey: string }[] = [
    { value: "completed", labelKey: "completed" },
    { value: "incomplete", labelKey: "incomplete" },
    { value: "rest", labelKey: "reclassifyRest" },
  ];
  const valid = confirmedPerformanceInput(interval, draft, progress) != null;
  const start = Number(draft.start), end = Number(draft.end);
  const canReview = draft.start.trim() !== "" && draft.end.trim() !== "" && (outcome === "rest" ? restSelectionCovered(interval, start, end, progress) : performanceSelectionCovered(interval, start, end, draft.measurement, progress));
  const submitAndAdvance = () => {
    if (saving) return;
    const reviewedDraft = { ...draft, reviewed: true };
    setDraft(reviewedDraft);
    onDraftChange?.(reviewedDraft);
    if (confirmedPerformanceInput(interval, reviewedDraft, progress) != null) {
      onSave(reviewedDraft, true);
    }
  };
  return <View style={styles.editor}>
    <Text style={styles.text}>{label("reviewHelp")}</Text>
    <View accessibilityRole="radiogroup" style={styles.gap}>
      <Text style={styles.text}>{label("outcome")}</Text>
      <View style={styles.row}>
        {outcomeChoices.map(opt => (
          <Pressable
            key={opt.value}
            accessibilityRole="radio"
            accessibilityState={{ checked: outcome === opt.value }}
            disabled={saving}
            onPress={() =>
              setDraft(d => {
                const next = {
                  ...d,
                  outcome: opt.value,
                  ...(opt.value !== "completed" ? { reps: "" } : {}),
                  reviewed: false,
                };
                onDraftChange?.(next);
                return next;
              })
            }
            style={[styles.button, outcome === opt.value && styles.selected]}
          >
            <Text style={styles.text}>{label(opt.labelKey)}</Text>
          </Pressable>
        ))}
      </View>
    </View>
    <View style={styles.row}>{field("start", "start")}{field("end", "end")}{outcome === "completed" && repsField()}</View>
    {outcome !== "rest" && <>
      {choices("loadMode", ["unresolved", "none", "weighted"], "loadMode")}
      {draft.loadMode === "weighted" && <>{field("weight", "weight")}{choices("unit", ["lb", "kg"], "unit")}{choices("basis", ["total", "per_implement"], "basis")}</>}
      {choices("measurement", ["set", "window"], "measurement")}
      {choices("technique", ["singles", "touch_and_go"], "technique")}
    </>}
    {onReviewVideo && <Pressable accessibilityRole="button" disabled={!canReview} onPress={() => onReviewVideo(start, end)} style={[styles.button, !canReview && styles.disabled]}><Text style={styles.text}>{label("selectedPlay")}</Text></Pressable>}
    <Pressable accessibilityRole="checkbox" accessibilityLabel={label("reviewed")} accessibilityState={{ checked: draft.reviewed }} disabled={saving} onPress={() => update("reviewed", !draft.reviewed)} style={styles.button}><Text style={styles.text}>{draft.reviewed ? "☑" : "☐"} {label("reviewed")}</Text></Pressable>
    {draft.reviewed && !valid && <Text accessibilityRole="alert" style={styles.error}>{label("invalid")}</Text>}
    <View style={styles.row}>
      <Pressable accessibilityRole="button" disabled={!valid || saving} onPress={() => onSave(draft, false)} style={[styles.button, (!valid || saving) && styles.disabled]}>
        <Text style={styles.text}>{label(saving ? "saving" : "save")}</Text>
      </Pressable>
      <Pressable accessibilityRole="button" disabled={saving} onPress={submitAndAdvance} style={[styles.saveNextButton, saving && styles.disabled]}>
        <Text style={styles.saveNextText}>{label("saveAndNext")}</Text>
      </Pressable>
      <Pressable accessibilityRole="button" disabled={saving} onPress={onClose} style={styles.button}>
        <Text style={styles.text}>{label("cancel")}</Text>
      </Pressable>
    </View>
  </View>;
}

function BenchmarkHistory({ data, sessionId }: { data: PerformanceBenchmarksResponse; sessionId: string }) {
  const records = data.records ?? [];
  return <View style={styles.gap}>
    <Text style={styles.title}>{label("history")}</Text>
    {records.length === 0 && <Text style={styles.text}>{label("noRecords")}</Text>}
    {records.map(r => {
      const comparison = (data.comparisons ?? []).find(c => c.current_record_id === r.id);
      const baseline = records.find(b => b.id === comparison?.baseline_record_id);
      const heavierBaseline = records.find(b => b.id === comparison?.heavier_load_baseline_record_id);
      return <View key={r.id} style={styles.editor}>
        <Text style={styles.text}>{r.movement} · {r.performed_at ? new Date(r.performed_at).toLocaleDateString() : label("unknown")}</Text>
        <Text style={styles.text}>{formatRecordSummary(r)}</Text>
        <Text style={styles.text}>{label(r.measurement)} · {label(r.technique)} · {r.workout_prescription || label("unknown")}</Text>
        <Text style={styles.text}>{label("rate", { value: r.reps_per_minute != null && Number.isFinite(r.reps_per_minute) ? r.reps_per_minute.toFixed(1) : label("unknown") })} · {r.rate_basis ? label(r.rate_basis) : label("unknown")}</Text>
        <Text style={styles.text}>{label("cycle", { value: r.median_cycle_seconds == null ? label("unknown") : r.median_cycle_seconds.toFixed(2) })}</Text>
        <RestCycleComparisons record={r} />
        {comparison && r.session_id === sessionId && <>
          <Text style={styles.text}>{label(comparison.kind)}{baseline ? ` · ${baseline.reps ?? label("noCount")} · ${loadLabel(baseline)}` : ""}</Text>
          {comparison.condition_differences.length > 0 && <Text style={styles.text}>{label("difference")}: {comparison.condition_differences.map(d => label(`differences.${d}`)).join(", ")}</Text>}
          {comparison.rate_change_percent != null && <Text style={styles.text}>{label("change", { value: `${comparison.rate_change_percent >= 0 ? "+" : ""}${comparison.rate_change_percent.toFixed(1)}` })}</Text>}
          {comparison.heavier_load_kg != null && comparison.heavier_load_kg > 0 && <Text style={styles.text}>{label("heavier", { value: comparison.heavier_load_kg.toFixed(1) })}{heavierBaseline ? ` · ${heavierBaseline.reps ?? label("noCount")} · ${loadLabel(heavierBaseline)}` : ""}</Text>}
        </>}
      </View>;
    })}
    {(data.best ?? []).map(r => <Text key={r.id} style={styles.text}>{label("best")}: {formatRecordSummary(r)} · {label("rate", { value: r.reps_per_minute != null && Number.isFinite(r.reps_per_minute) ? r.reps_per_minute.toFixed(1) : label("unknown") })} · {label(r.measurement)} · {label(r.technique)} · {r.workout_prescription || label("unknown")}</Text>)}
    <Text style={styles.text}>{label("scope")}</Text>
  </View>;
}

export function WorkoutProgressCard({
  sessionId,
  profileId,
  onReviewVideo,
  wodDescription,
  inputStatus,
  onConfirmed,
  defaultExpanded = false,
  standalone = false,
}: {
  sessionId: string;
  profileId?: number;
  onReviewVideo?: (start: number, end: number) => void;
  wodDescription?: string;
  inputStatus?: HistoryInputStatus;
  onConfirmed?: () => void;
  defaultExpanded?: boolean;
  standalone?: boolean;
}) {
  useLocale();
  const scope = `${profileId}:${sessionId}`;
  const activeScope = useRef(scope);
  activeScope.current = scope;
  const request = useRef(0);
  const [expanded, setExpanded] = useState(Boolean(defaultExpanded));
  const showContent = standalone || expanded;
  const [data, setData] = useState<WorkoutProgressResponse>();
  const [loading, setLoading] = useState(false);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");
  const [notice, setNotice] = useState("");
  const [selected, setSelected] = useState<string>();
  const [hideRest, setHideRest] = useState(false);
  const [autoReviewVideo, setAutoReviewVideo] = useState(false);
  const [benchmarks, setBenchmarks] = useState<PerformanceBenchmarksResponse>();
  const [benchmarkError, setBenchmarkError] = useState(false);
  const [movement, setMovement] = useState("");
  const [revision, setRevision] = useState(0);
  const draftsRef = useRef<Record<string, PerformanceDraft>>({});
  const movementDefaultsRef = useRef<Record<string, MovementDraftDefaults>>({});

  useEffect(() => {
    const number = ++request.current;
    draftsRef.current = {};
    movementDefaultsRef.current = {};
    setData(undefined);
    setSelected(undefined);
    setHideRest(false);
    setAutoReviewVideo(false);
    setBenchmarks(undefined);
    setMovement("");
    setNotice("");
    setError("");
    setSaving(false);
    setBenchmarkError(false);
    if (!showContent || !profileId) return;
    const controller = new AbortController();
    setLoading(true);
    getWorkoutProgress(sessionId, controller.signal)
      .then(r => { if (request.current === number) setData(r); })
      .catch(() => { if (request.current === number) setError(label("failed")); })
      .finally(() => { if (request.current === number) setLoading(false); });
    return () => { ++request.current; controller.abort(); };
  }, [scope, sessionId, profileId, showContent, revision]);

  useEffect(() => {
    setBenchmarks(undefined);
    setBenchmarkError(false);
    if (!showContent || !profileId || !movement) return;
    const controller = new AbortController();
    let active = true;
    getPerformanceBenchmarks(profileId, movement, controller.signal)
      .then(r => { if (active) setBenchmarks(r); })
      .catch(() => { if (active) setBenchmarkError(true); });
    return () => { active = false; controller.abort(); };
  }, [scope, profileId, movement, showContent, data]);

  const progressIntervals = useMemo(
    () => (data?.progress ? timelineProgressIntervals(data.progress, data.records) : []),
    [data],
  );
  const exerciseIntervals = useMemo(
    () => progressIntervals.filter(row => row.activity === "exercise").sort((a, b) => a.start_secs - b.start_secs),
    [progressIntervals],
  );
  const confirmedExerciseCount = useMemo(
    () => exerciseIntervals.filter(row => findCoveringConfirmedRecord(row, data?.records ?? []) != null).length,
    [exerciseIntervals, data?.records],
  );
  const unconfirmedExerciseIntervals = useMemo(
    () => exerciseIntervals.filter(row => findCoveringConfirmedRecord(row, data?.records ?? []) == null),
    [exerciseIntervals, data?.records],
  );
  const restIntervalCount = useMemo(
    () => progressIntervals.filter(row => row.activity === "rest").length,
    [progressIntervals],
  );
  const batchConfirmCandidates = useMemo(
    () => buildBatchConfirmableRecords(data?.progress, data?.records ?? [], wodDescription, movementDefaultsRef.current),
    [data?.progress, data?.records, wodDescription],
  );

  const save = async (interval: WorkoutProgressInterval, draft: PerformanceDraft, advance = false) => {
    const record = confirmedPerformanceInput(interval, draft, data?.progress ?? undefined);
    if (!record || !data?.progress || saving) return;
    const submittedSource = data.progress.source_version;
    const number = request.current;
    setSaving(true);
    setError("");
    setNotice("");
    try {
      const result = await confirmPerformanceRecords(sessionId, { source_version: submittedSource, records: [record] });
      if (number !== request.current || activeScope.current !== scope) return;
      delete draftsRef.current[interval.id];
      const outcome = normalizePerformanceOutcome(record.outcome);
      if (outcome !== "rest" && interval.movement?.trim()) {
        movementDefaultsRef.current[interval.movement.trim().toLowerCase()] = {
          loadMode: draft.loadMode,
          weight: draft.weight,
          unit: draft.unit,
          basis: draft.basis,
          technique: draft.technique,
        };
      }
      const nextInterval = advance && result.progress?.source_version === submittedSource
        ? timelineProgressIntervals(result.progress, result.records)
          .filter(row =>
            row.activity === "exercise" &&
            row.id !== interval.id &&
            row.id !== record.interval_id &&
            row.start_secs >= record.end_secs - 1e-6 &&
            !findCoveringConfirmedRecord(row, result.records),
          )
          .sort((a, b) => a.start_secs - b.start_secs)[0]
        : undefined;
      setData(result);
      setSelected(nextInterval?.id);
      if (nextInterval?.movement?.trim()) {
        setMovement(nextInterval.movement.trim());
      } else if (outcome !== "rest" && interval.movement?.trim()) {
        setMovement(interval.movement);
      }
      setNotice(
        advance && !nextInterval
          ? label("savedNoMoreUnconfirmed")
          : label("saved"),
      );
      onConfirmed?.();
      if (
        nextInterval &&
        autoReviewVideo &&
        onReviewVideo &&
        Number.isFinite(nextInterval.start_secs)
      ) {
        onReviewVideo(nextInterval.start_secs, nextInterval.end_secs);
      }
    } catch (e) {
      if (number !== request.current || activeScope.current !== scope) return;
      if ((e as { status?: number })?.status === 409) {
        draftsRef.current = {};
        setSelected(undefined);
        setBenchmarks(undefined);
        setError(label("stale"));
        try {
          const latest = await getWorkoutProgress(sessionId);
          if (number === request.current && activeScope.current === scope) {
            setData(latest);
            setMovement("");
          }
        } catch {
          /* Keep the review notice; the explicit reload remains available. */
        }
      } else {
        setError(label("failed"));
      }
    } finally {
      if (number === request.current && activeScope.current === scope) setSaving(false);
    }
  };

  const executeBatchConfirm = async () => {
    if (!data?.progress || batchConfirmCandidates.length === 0 || saving) return;
    const submittedSource = data.progress.source_version;
    const count = batchConfirmCandidates.length;
    const number = request.current;
    setSaving(true);
    setError("");
    setNotice("");
    try {
      const result = await confirmPerformanceRecords(sessionId, {
        source_version: submittedSource,
        records: batchConfirmCandidates,
      });
      if (number !== request.current || activeScope.current !== scope) return;
      draftsRef.current = {};
      setData(result);
      setSelected(undefined);
      setNotice(label("batchConfirmedNotice", { count }));
      onConfirmed?.();
    } catch (e) {
      if (number !== request.current || activeScope.current !== scope) return;
      if ((e as { status?: number })?.status === 409) {
        draftsRef.current = {};
        setSelected(undefined);
        setBenchmarks(undefined);
        setError(label("stale"));
        try {
          const latest = await getWorkoutProgress(sessionId);
          if (number === request.current && activeScope.current === scope) {
            setData(latest);
            setMovement("");
          }
        } catch {
          /* Keep the review notice; the explicit reload remains available. */
        }
      } else {
        setError(label("failed"));
      }
    } finally {
      if (number === request.current && activeScope.current === scope) setSaving(false);
    }
  };

  const requestBatchConfirm = () => {
    if (batchConfirmCandidates.length === 0 || saving) return;
    Alert.alert(
      label("batchConfirmTitle"),
      label("batchConfirmBody", { count: batchConfirmCandidates.length }),
      [
        { text: t("common.cancel"), style: "cancel" },
        {
          text: label("batchConfirmAction"),
          onPress: () => {
            void executeBatchConfirm();
          },
        },
      ],
    );
  };

  const jumpToNextUnconfirmed = () => {
    if (unconfirmedExerciseIntervals.length === 0) return;
    const currentIndex = selected
      ? exerciseIntervals.findIndex(row => row.id === selected)
      : -1;
    const nextAfterSelected =
      currentIndex >= 0
        ? unconfirmedExerciseIntervals.find(
            row => row.start_secs > exerciseIntervals[currentIndex].start_secs,
          )
        : undefined;
    const target = nextAfterSelected ?? unconfirmedExerciseIntervals[0];
    setSelected(target.id);
    if (target.movement?.trim()) setMovement(target.movement.trim());
    setNotice("");
    if (
      autoReviewVideo &&
      onReviewVideo &&
      Number.isFinite(target.start_secs)
    ) {
      onReviewVideo(target.start_secs, target.end_secs);
    }
  };

  if (!profileId) return null;
  const progressPct =
    exerciseIntervals.length > 0
      ? Math.round((confirmedExerciseCount / exerciseIntervals.length) * 100)
      : 0;

  return <View style={standalone ? styles.standaloneCard : styles.card}>
    {!standalone && (
      <Pressable
        accessibilityRole="button"
        accessibilityState={{ expanded }}
        onPress={() => setExpanded(v => !v)}
        style={styles.accordionHeader}
      >
        <Text style={styles.title}>{label("title")} · {expanded ? "−" : "+"}</Text>
        {inputStatus && inputStatus.exercise_interval_count > 0 && (
          <View
            style={[
              styles.headerStatusChip,
              inputStatus.performance_missing
                ? styles.headerStatusChipWarning
                : styles.headerStatusChipConfirmed,
            ]}
          >
            <Text
              style={[
                styles.headerStatusChipText,
                inputStatus.performance_missing
                  ? styles.headerStatusChipWarningText
                  : styles.headerStatusChipConfirmedText,
              ]}
            >
              {inputStatus.performance_missing
                ? label("collapsedUnconfirmed", {
                    confirmed: inputStatus.confirmed_interval_count,
                    total: inputStatus.exercise_interval_count,
                  })
                : label("collapsedConfirmed", {
                    confirmed: inputStatus.confirmed_interval_count,
                    total: inputStatus.exercise_interval_count,
                  })}
            </Text>
          </View>
        )}
      </Pressable>
    )}
    {showContent && <>
      <Text style={styles.text}>{label("boundary")}</Text>
      {loading && <ActivityIndicator accessibilityLabel={label("loading")} color={T.electricBlue} />}
      {!!error && <><Text accessibilityRole="alert" style={styles.error}>{error}</Text><Pressable accessibilityRole="button" onPress={() => setRevision(v => v + 1)} style={styles.button}><Text style={styles.text}>{label("refresh")}</Text></Pressable></>}
      {!!notice && <Text style={styles.text}>{notice}</Text>}
      {data && !data.progress && <Text style={styles.text}>{label("unavailable")}</Text>}

      {exerciseIntervals.length > 0 && (
        <View testID="mobile-confirmation-progress-bar" style={styles.progressBox}>
          <View style={styles.headerRow}>
            <Text style={styles.progressTitle}>
              {label("progressCount", {
                confirmed: confirmedExerciseCount,
                total: exerciseIntervals.length,
              })}
            </Text>
            <Text style={styles.progressMeta}>
              {unconfirmedExerciseIntervals.length === 0
                ? label("allConfirmed")
                : label("remainingCount", { count: unconfirmedExerciseIntervals.length })}
            </Text>
          </View>
          <View style={styles.progressTrack}>
            <View style={[styles.progressFill, { width: `${progressPct}%` }]} />
          </View>
          <View style={styles.legendRow} testID="confirmation-status-legend">
            <View style={styles.aiObservedBadge}>
              <Text style={styles.aiObservedText}>{label("legendAi")}</Text>
            </View>
            <View style={styles.needsConfirmBadge}>
              <Text style={styles.needsConfirmText}>{label("legendNeedsCheck")}</Text>
            </View>
            <View style={styles.confirmedPill}>
              <Text style={styles.confirmedPillText}>✓ {label("legendConfirmed")}</Text>
            </View>
          </View>
          {batchConfirmCandidates.length > 0 && (
            <Pressable
              accessibilityRole="button"
              disabled={saving}
              onPress={requestBatchConfirm}
              style={[styles.batchButton, saving && styles.disabled]}
            >
              <Text style={styles.batchButtonText}>
                {label("batchConfirm", { count: batchConfirmCandidates.length })}
              </Text>
            </Pressable>
          )}
          <View style={styles.row}>
            <Pressable
              accessibilityRole="button"
              disabled={unconfirmedExerciseIntervals.length === 0 || saving}
              onPress={jumpToNextUnconfirmed}
              style={[
                styles.progressActionButton,
                (unconfirmedExerciseIntervals.length === 0 || saving) && styles.disabled,
              ]}
            >
              <Text style={styles.text}>{label("jumpNextUnconfirmed")}</Text>
            </Pressable>
            {restIntervalCount > 0 && (
              <Pressable
                accessibilityRole="button"
                accessibilityState={{ selected: hideRest }}
                onPress={() => setHideRest(prev => !prev)}
                style={[styles.progressActionButton, hideRest && styles.selected]}
              >
                <Text style={styles.text}>
                  {hideRest
                    ? label("showRest", { count: restIntervalCount })
                    : label("hideRest", { count: restIntervalCount })}
                </Text>
              </Pressable>
            )}
            {onReviewVideo && (
              <Pressable
                accessibilityRole="switch"
                accessibilityState={{ checked: autoReviewVideo }}
                onPress={() => setAutoReviewVideo(prev => !prev)}
                style={[styles.progressActionButton, autoReviewVideo && styles.selected]}
              >
                <Text style={[styles.text, autoReviewVideo && styles.selectedText]}>
                  {label(autoReviewVideo ? "autoReviewVideoOn" : "autoReviewVideoOff")}
                </Text>
              </Pressable>
            )}
          </View>
        </View>
      )}

      {data && progressIntervals.map(interval => {
        if (interval.activity === "rest") {
          if (hideRest) return null;
          return <View key={interval.id} testID={`rest-interval-${interval.id}`} style={styles.restRow}>
            <Text style={styles.restText}>{progressTime(interval.start_secs)}–{progressTime(interval.end_secs)} · {label("rest")}</Text>
            {onReviewVideo && <Pressable accessibilityRole="button" onPress={() => onReviewVideo(interval.start_secs, interval.end_secs)} style={styles.compactButton}><Text style={styles.restText}>{label("play")}</Text></Pressable>}
          </View>;
        }
        const record = data.records.find(r => r.interval_id === interval.id);
        const coveringConfirmed = findCoveringConfirmedRecord(interval, data.records);
        const isConfirmed = coveringConfirmed != null;
        const isNeedsConfirmation = !isConfirmed && record?.status === "needs_confirmation";
        return <View key={interval.id} testID={`exercise-interval-${interval.id}`} style={[styles.editor, isConfirmed && styles.confirmedEditor, isNeedsConfirmation && styles.needsConfirmEditor]}>
          <View style={styles.headerRow}>
            <Text style={styles.title}>{progressTime(interval.start_secs)}–{progressTime(interval.end_secs)} · {interval.movement || label("unknown")}</Text>
            {isConfirmed ? (
              <View style={styles.confirmedPill}>
                <Text style={styles.confirmedPillText}>✓ {label("confirmed")}</Text>
              </View>
            ) : isNeedsConfirmation ? (
              <View style={styles.needsConfirmBadge}>
                <Text style={styles.needsConfirmText}>{label("needsConfirmation")}</Text>
              </View>
            ) : (
              <View style={styles.aiObservedBadge}>
                <Text style={styles.aiObservedText}>{label("aiObservedUnconfirmed")}</Text>
              </View>
            )}
          </View>
          {interval.activity === "exercise" && <>
            <Text style={styles.text}>{label("observedReps", { count: observedReps(interval) ?? label("unknown") })}</Text>
            <Text style={styles.text}>{interval.load ? `${loadLabel(interval)} · ${label("candidate")}` : label("unknown")}</Text>
            {record && <><Text style={[styles.text, record.status === "confirmed" && styles.confirmedBadge]}>{label(record.status === "confirmed" ? "confirmed" : "needsConfirmation")} · {progressTime(record.start_secs)}–{progressTime(record.end_secs)} · {formatRecordSummary(record)}</Text><RestCycleComparisons record={record} /></>}
          </>}
          <View style={styles.row}>
            {onReviewVideo && <Pressable accessibilityRole="button" onPress={() => onReviewVideo(interval.start_secs, interval.end_secs)} style={styles.button}><Text style={styles.text}>{label("play")}</Text></Pressable>}
            {interval.activity === "exercise" && interval.movement && <Pressable accessibilityRole="button" disabled={saving} onPress={() => { setSelected(interval.id); setMovement(interval.movement!); setNotice(""); }} style={styles.button}><Text style={styles.text}>{label("edit")}</Text></Pressable>}
            {interval.activity === "exercise" && interval.movement && <Pressable accessibilityRole="button" onPress={() => setMovement(interval.movement!)} style={styles.button}><Text style={styles.text}>{label("benchmarks")}</Text></Pressable>}
          </View>
          <ObservationEvidence interval={interval} />
          {selected === interval.id && <RecordEditor key={`${data.progress?.source_version}:${interval.id}`} interval={interval} progress={data.progress!} record={record ?? coveringConfirmed} initialDraft={draftsRef.current[interval.id]} movementDefaults={rememberedMovementDefaults(interval.movement, data.records, movementDefaultsRef.current)} onDraftChange={nextDraft => { draftsRef.current[interval.id] = nextDraft; if (interval.movement?.trim()) { movementDefaultsRef.current[interval.movement.trim().toLowerCase()] = { loadMode: nextDraft.loadMode, weight: nextDraft.weight, unit: nextDraft.unit, basis: nextDraft.basis, technique: nextDraft.technique }; } }} saving={saving} onSave={(draft, advance) => void save(interval, draft, advance)} onClose={() => setSelected(undefined)} onReviewVideo={onReviewVideo} />}
        </View>;
      })}
      {data?.progress?.unassessed.filter(isDisplayableProgressGap).map((gap, i) => <Text key={i} style={styles.error}>{label("unassessed")} · {label(gap.clock === "capture" ? "captureClock" : "mediaClock")} {progressTime(gap.start_secs)}–{progressTime(gap.end_secs)} · {label("unknown")}</Text>)}
      {data?.records.filter(r => r.status === "needs_confirmation" && !data.progress?.intervals.some(i => i.id === r.interval_id)).map(r => <Text key={`stale:${r.id}`} style={styles.error}>{label("needsConfirmation")}{r.movement ? ` · ${r.movement}` : ""} · {formatRecordSummary(r)}</Text>)}
      {benchmarkError && <><Text accessibilityRole="alert" style={styles.error}>{label("benchmarkFailed")}</Text><Pressable accessibilityRole="button" onPress={() => setData(d => d ? { ...d } : d)} style={styles.button}><Text style={styles.text}>{label("retry")}</Text></Pressable></>}
      {benchmarks && <BenchmarkHistory data={benchmarks} sessionId={sessionId} />}
    </>}
  </View>;
}

const styles = StyleSheet.create({
  standaloneCard: {
    gap: 10,
  },
  card: {
    backgroundColor: T.surfaceMuted,
    borderRadius: 12,
    borderWidth: 1,
    borderColor: T.border,
    padding: 12,
    marginVertical: 8,
    gap: 10,
  },
  accordionHeader: {
    flexDirection: "row",
    flexWrap: "wrap",
    alignItems: "center",
    justifyContent: "space-between",
    minHeight: 44,
    gap: 8,
  },
  headerStatusChip: {
    paddingHorizontal: 8,
    paddingVertical: 3,
    borderRadius: 6,
    borderWidth: 1,
  },
  headerStatusChipWarning: {
    backgroundColor: T.statusWarningBg,
    borderColor: T.statusWarningBorder,
  },
  headerStatusChipConfirmed: {
    backgroundColor: T.volt,
    borderColor: T.voltBorder,
  },
  headerStatusChipText: {
    fontSize: 12,
    fontWeight: "700",
    flexShrink: 1,
  },
  headerStatusChipWarningText: {
    color: T.statusWarning,
  },
  headerStatusChipConfirmedText: {
    color: T.voltInk,
  },
  progressBox: {
    backgroundColor: T.surface,
    borderRadius: 12,
    borderWidth: 1,
    borderColor: T.border,
    padding: 12,
    gap: 10,
  },
  progressTitle: {
    color: T.ink,
    fontSize: 13,
    fontWeight: "800",
    flexShrink: 1,
  },
  progressMeta: {
    color: T.inkSecondary,
    fontSize: 12,
    fontWeight: "600",
    flexShrink: 1,
  },
  progressTrack: {
    height: 10,
    width: "100%",
    borderRadius: 5,
    backgroundColor: T.surfaceInverse,
    overflow: "hidden",
  },
  progressFill: {
    height: "100%",
    borderRadius: 5,
    backgroundColor: T.volt,
  },
  legendRow: {
    flexDirection: "row",
    flexWrap: "wrap",
    alignItems: "center",
    gap: 6,
  },
  progressActionButton: {
    minHeight: 44,
    justifyContent: "center",
    paddingVertical: 9,
    paddingHorizontal: 12,
    borderWidth: 1,
    borderColor: T.borderStrong,
    borderRadius: 8,
    backgroundColor: T.surface,
  },
  batchButton: {
    width: "100%",
    minHeight: 44,
    alignItems: "center",
    justifyContent: "center",
    paddingVertical: 10,
    paddingHorizontal: 14,
    borderWidth: 1,
    borderColor: T.voltBorder,
    borderRadius: 10,
    backgroundColor: T.volt,
  },
  batchButtonText: {
    color: T.voltInk,
    fontSize: 13,
    fontWeight: "900",
  },
  editor: {
    padding: 10,
    borderWidth: 1,
    borderColor: T.border,
    borderRadius: 10,
    backgroundColor: T.surface,
    gap: 8,
  },
  confirmedEditor: {
    borderColor: T.statusFreshBorder,
    backgroundColor: T.statusFreshBg,
  },
  needsConfirmEditor: {
    borderColor: T.statusWarningBorder,
    backgroundColor: T.statusWarningBg,
  },
  restRow: {
    flexDirection: "row",
    alignItems: "center",
    justifyContent: "space-between",
    paddingVertical: 6,
    paddingHorizontal: 10,
    borderWidth: 1,
    borderColor: T.border,
    borderRadius: 8,
    backgroundColor: T.surface,
    gap: 8,
  },
  restText: { color: T.inkSecondary, fontSize: 12, flexShrink: 1 },
  compactButton: {
    minHeight: 44,
    justifyContent: "center",
    paddingVertical: 8,
    paddingHorizontal: 12,
    borderWidth: 1,
    borderColor: T.borderStrong,
    borderRadius: 6,
    backgroundColor: T.surfaceMuted,
  },
  evidenceToggle: {
    minHeight: 44,
    justifyContent: "center",
    alignSelf: "flex-start",
    paddingRight: 8,
  },
  headerRow: { flexDirection: "row", flexWrap: "wrap", alignItems: "center", justifyContent: "space-between", gap: 6 },
  confirmedBadge: { color: T.statusFresh, fontSize: 12, fontWeight: "700" },
  confirmedPill: {
    paddingHorizontal: 8,
    paddingVertical: 3,
    borderRadius: 6,
    borderWidth: 1,
    borderColor: T.voltBorder,
    backgroundColor: T.volt,
  },
  confirmedPillText: {
    color: T.voltInk,
    fontSize: 12,
    fontWeight: "800",
    flexShrink: 1,
  },
  needsConfirmBadge: {
    paddingHorizontal: 8,
    paddingVertical: 3,
    borderRadius: 6,
    borderWidth: 1,
    borderColor: T.statusWarningBorder,
    backgroundColor: T.statusWarningBg,
  },
  needsConfirmText: { color: T.statusWarning, fontSize: 12, fontWeight: "700", flexShrink: 1 },
  aiObservedBadge: {
    paddingHorizontal: 8,
    paddingVertical: 3,
    borderRadius: 6,
    borderWidth: 1,
    borderStyle: "dashed",
    borderColor: T.borderStrong,
    backgroundColor: T.surfaceMuted,
  },
  aiObservedText: { color: T.inkSecondary, fontSize: 12, fontWeight: "600", flexShrink: 1 },
  gap: { gap: 8 },
  title: { color: T.ink, fontWeight: "800", fontSize: 14, flexShrink: 1 },
  text: { color: T.inkSecondary, fontSize: 12, flexShrink: 1 },
  selectedText: { color: T.electricBlue, fontWeight: "700" },
  row: { flexDirection: "row", flexWrap: "wrap", gap: 8 },
  field: { gap: 4, minWidth: 95 },
  repsFieldWrap: { gap: 6, minWidth: 170 },
  repsStepperRow: {
    flexDirection: "row",
    alignItems: "center",
    gap: 6,
  },
  stepperBtn: {
    width: 44,
    height: 44,
    borderRadius: 8,
    borderWidth: 1,
    borderColor: T.borderStrong,
    backgroundColor: T.surface,
    alignItems: "center",
    justifyContent: "center",
  },
  stepperBtnText: {
    fontSize: 20,
    fontWeight: "800",
    color: T.ink,
    lineHeight: 22,
  },
  repsInput: {
    minWidth: 64,
    textAlign: "center",
    fontWeight: "800",
  },
  aiCountShortcut: {
    minHeight: 44,
    justifyContent: "center",
    alignSelf: "flex-start",
    paddingHorizontal: 12,
    paddingVertical: 8,
    borderRadius: 8,
    borderWidth: 1,
    borderStyle: "dashed",
    borderColor: T.electricBlueBorder,
    backgroundColor: T.electricBlueBg,
  },
  aiCountShortcutText: {
    fontSize: 12,
    fontWeight: "700",
    color: T.electricBlue,
  },
  input: {
    padding: 10,
    borderWidth: 1,
    borderColor: T.borderStrong,
    borderRadius: 8,
    color: T.ink,
    backgroundColor: T.surfaceMuted,
  },
  button: {
    minHeight: 44,
    justifyContent: "center",
    paddingVertical: 10,
    paddingHorizontal: 12,
    borderWidth: 1,
    borderColor: T.borderStrong,
    borderRadius: 8,
    backgroundColor: T.surface,
  },
  saveNextButton: {
    minHeight: 44,
    justifyContent: "center",
    paddingVertical: 10,
    paddingHorizontal: 12,
    borderWidth: 1,
    borderColor: T.statusFreshBorder,
    borderRadius: 8,
    backgroundColor: T.statusFreshBg,
  },
  saveNextText: {
    color: T.statusFresh,
    fontSize: 12,
    fontWeight: "700",
    flexShrink: 1,
  },
  selected: {
    backgroundColor: T.electricBlueBg,
    borderColor: T.electricBlue,
  },
  error: { color: T.statusWarning, fontWeight: "600", fontSize: 12 },
  disabled: { opacity: 0.45 },
});
