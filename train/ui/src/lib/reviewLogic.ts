import type { ClipFilter, Decision, RowView, SessionFilter, SessionView, TrackingAnchor } from '../types.ts'

export const DECISION_LABELS: Record<Decision, string> = {
  accept: '채택',
  reject: '제외',
  pending: '대기',
}

export const CONF_LABELS: Record<string, string> = {
  confirmed_exact: '웹확정 일치',
  confirmed_count_mismatch: '웹확정 횟수불일치',
  confirmed_interval: '웹확정 구간',
  confirmed_incomplete: '⚠ 웹확정 미완료',
  confirmed_rest: '웹확정 휴식',
  rest_override: '⚠ 웹에서 휴식 교정됨',
  confirmed_movement_mismatch: '⚠ 웹확정 동작불일치',
}

export const REST_SOURCE_LABELS: Record<string, string> = {
  confirmed_rest: '확정 휴식',
  observed_rest: '관찰 휴식',
  skipped_non_exercise: '비운동',
}

export function fmtSec(n: number): string {
  return Number(n).toFixed(2)
}

export function formatPeriod(r: RowView): string {
  return `${fmtSec(r.start_sec)}–${fmtSec(r.end_sec)}초`
}

export function rowNumberLabel(indexInSession: number): string {
  return String(indexInSession + 1).padStart(3, '0')
}

export function canonicalMovement(name: string): string {
  const cleaned = String(name ?? '').trim()
  const low = cleaned.toLowerCase()
  return low === 'rest' || low === '휴식' ? 'Rest' : cleaned
}

export function origMovement(r: RowView): string {
  return r.original_movement || r.movement
}

export function effectiveMovement(r: RowView, relabels: ReadonlyMap<string, string>): string {
  return canonicalMovement(relabels.get(r.id) || origMovement(r))
}

export function isRelabeled(r: RowView | null | undefined, relabels: ReadonlyMap<string, string>): boolean {
  if (!r) return false
  const val = relabels.get(r.id)
  if (!val) return false
  return canonicalMovement(val) !== canonicalMovement(origMovement(r))
}

export function isRest(r: RowView | null | undefined, relabels: ReadonlyMap<string, string>): boolean {
  if (!r) return false
  const mov = effectiveMovement(r, relabels).trim().toLowerCase()
  if (mov) return mov === 'rest' || mov === '휴식'
  return r.sample_kind === 'rest'
}

export function isWarn(r: RowView | null | undefined): boolean {
  if (!r) return false
  return (
    r.confirmation_status === 'rest_override' ||
    r.confirmation_status === 'confirmed_count_mismatch' ||
    r.confirmation_status === 'confirmed_movement_mismatch' ||
    r.confirmation_status === 'confirmed_incomplete' ||
    Number(r.tracking_boxes) === 0
  )
}

export function hasPred(r: RowView | null | undefined): boolean {
  return Boolean(r && r.pred_movement && Number.isFinite(Number(r.pred_conf)))
}

export function isPredKnown(
  r: RowView | null | undefined,
  relabels: ReadonlyMap<string, string>,
  predClasses: ReadonlySet<string>,
): boolean {
  if (!r) return false
  return predClasses.has(effectiveMovement(r, relabels))
}

export function isPredUnknown(
  r: RowView | null | undefined,
  relabels: ReadonlyMap<string, string>,
  predClasses: ReadonlySet<string>,
): boolean {
  if (!r || predClasses.size === 0) return false
  return !predClasses.has(effectiveMovement(r, relabels))
}

export function isPredMismatch(
  r: RowView | null | undefined,
  relabels: ReadonlyMap<string, string>,
  predClasses: ReadonlySet<string>,
): boolean {
  return (
    hasPred(r) &&
    isPredKnown(r, relabels, predClasses) &&
    r!.pred_movement !== effectiveMovement(r!, relabels)
  )
}

export function isPredLowConf(r: RowView | null | undefined): boolean {
  return hasPred(r) && Number(r!.pred_conf) < 0.75
}

export function isPredReview(
  r: RowView | null | undefined,
  relabels: ReadonlyMap<string, string>,
  predClasses: ReadonlySet<string>,
): boolean {
  return isPredMismatch(r, relabels, predClasses) || isPredLowConf(r)
}

export function isBulkFlagged(
  r: RowView,
  relabels: ReadonlyMap<string, string>,
  predClasses: ReadonlySet<string>,
): boolean {
  return isWarn(r) || isPredReview(r, relabels, predClasses) || isPredUnknown(r, relabels, predClasses)
}

export function bulkAcceptTargets(
  rows: readonly RowView[],
  activeSessionRowIds: ReadonlySet<string>,
  decisions: ReadonlyMap<string, Decision>,
  relabels: ReadonlyMap<string, string>,
  predClasses: ReadonlySet<string>,
  brokenIds: ReadonlySet<string>,
  skipFlagged: boolean,
): RowView[] {
  return rows.filter(
    (r) =>
      activeSessionRowIds.has(r.id) &&
      decisions.get(r.id) === 'pending' &&
      !brokenIds.has(r.id) &&
      (!skipFlagged || !isBulkFlagged(r, relabels, predClasses)),
  )
}

export function buildBulkAcceptMutation(
  targets: readonly RowView[],
  currentDecisions: ReadonlyMap<string, Decision>,
): { payload: Record<string, Decision>; undoEntries: Array<[string, Decision]> } {
  const payload: Record<string, Decision> = {}
  const undoEntries: Array<[string, Decision]> = []
  const seen = new Set<string>()
  for (const r of targets) {
    if (seen.has(r.id)) continue
    seen.add(r.id)
    payload[r.id] = 'accept'
    undoEntries.push([r.id, currentDecisions.get(r.id) ?? 'pending'])
  }
  return { payload, undoEntries }
}

export function buildBulkUndoMutation(
  undoEntries: ReadonlyArray<[string, Decision]>,
): Record<string, Decision> {
  const payload: Record<string, Decision> = {}
  for (const [id, prevDec] of undoEntries) {
    payload[id] = prevDec
  }
  return payload
}

export function sessionMatchesFilter(
  s: SessionView,
  filter: SessionFilter,
  decisions: ReadonlyMap<string, Decision>,
  relabels: ReadonlyMap<string, string>,
  predClasses: ReadonlySet<string>,
): boolean {
  if (filter === 'all') return true
  if (filter === 'waiting') return s.rows.some((r) => decisions.get(r.id) === 'pending')
  if (filter === 'trained') return s.train_status_code === 'trained'
  if (filter === 'untrained') {
    return ['untrained', 'needs_retrain', 'stale', 'partial_trained'].includes(s.train_status_code)
  }
  if (filter === 'warn') return s.rows.some(isWarn)
  if (filter === 'pred_mismatch') return s.rows.some((r) => isPredReview(r, relabels, predClasses))
  return true
}

export function clipMatchesFilter(
  r: RowView,
  stateFilter: ClipFilter,
  movementFilter: string,
  decisions: ReadonlyMap<string, Decision>,
  relabels: ReadonlyMap<string, string>,
  predClasses: ReadonlySet<string>,
): boolean {
  const dec = decisions.get(r.id) ?? 'pending'
  if (stateFilter === 'rest') {
    if (!isRest(r, relabels)) return false
  } else if (stateFilter === 'warn') {
    if (!isWarn(r)) return false
  } else if (stateFilter === 'pred_mismatch') {
    if (!isPredReview(r, relabels, predClasses)) return false
  } else if (stateFilter === 'relabeled') {
    if (!isRelabeled(r, relabels)) return false
  } else if (stateFilter !== 'all' && stateFilter !== dec) {
    return false
  }
  if (movementFilter !== 'all' && effectiveMovement(r, relabels) !== movementFilter) {
    return false
  }
  return true
}

export function nextAfterDecision(
  filtered: readonly RowView[],
  currentId: string,
  stateFilter: ClipFilter,
  sessions: readonly SessionView[],
  visibleSessionIndices: readonly number[],
  activeSessionIndex: number,
  decisions: ReadonlyMap<string, Decision>,
): { nextRowId: string | null; nextSessionIndex: number | null } {
  const pendingMode = stateFilter === 'all' || stateFilter === 'pending'
  const idx = filtered.findIndex((r) => r.id === currentId)
  const nextInList = filtered
    .slice(idx + 1)
    .find((row) => !pendingMode || decisions.get(row.id) === 'pending')
  if (nextInList) {
    return { nextRowId: nextInList.id, nextSessionIndex: null }
  }
  if (pendingMode) {
    const visPos = visibleSessionIndices.indexOf(activeSessionIndex)
    const nextSess =
      visPos >= 0
        ? visibleSessionIndices
            .slice(visPos + 1)
            .find((k) => sessions[k]?.rows.some((r) => decisions.get(r.id) === 'pending'))
        : undefined
    if (nextSess !== undefined) {
      return { nextRowId: null, nextSessionIndex: nextSess }
    }
  }
  return { nextRowId: currentId, nextSessionIndex: null }
}

export function clipDuration(r: RowView): number {
  const cs = Number(r.clip_start_sec)
  const ce = Number(r.clip_end_sec)
  if (Number.isFinite(cs) && Number.isFinite(ce) && ce > cs) {
    return ce - cs
  }
  return Number(r.end_sec) - Number(r.start_sec)
}

export function coreStart(r: RowView): number {
  return Number.isFinite(Number(r.core_offset_start)) ? Number(r.core_offset_start) : 0
}

export function coreEnd(r: RowView): number {
  const ce = Number(r.core_offset_end)
  return Number.isFinite(ce) && ce > 0 ? ce : Number(r.end_sec) - Number(r.start_sec)
}

export function hasPadding(r: RowView | null | undefined): boolean {
  if (!r) return false
  return clipDuration(r) > Number(r.end_sec) - Number(r.start_sec) + 0.05
}

export function selectActiveAnchor(
  anchors: readonly TrackingAnchor[] | undefined,
  currentTime: number,
): TrackingAnchor | null {
  if (!anchors || anchors.length === 0) return null
  let best: TrackingAnchor | null = null
  let bestDt = Infinity
  for (const a of anchors) {
    if (a.nearest) continue
    const dt = Math.abs(Number(a.t) - currentTime)
    if (dt <= 2.5 && dt < bestDt) {
      bestDt = dt
      best = a
    }
  }
  if (best) return best
  return anchors.find((a) => Boolean(a.nearest)) ?? null
}

export function computeContainedRect(
  containerW: number,
  containerH: number,
  videoW: number,
  videoH: number,
): { ox: number; oy: number; rw: number; rh: number } | null {
  if (containerW <= 0 || containerH <= 0 || videoW <= 0 || videoH <= 0) {
    return null
  }
  const scale = Math.min(containerW / videoW, containerH / videoH)
  const rw = videoW * scale
  const rh = videoH * scale
  return {
    ox: (containerW - rw) * 0.5,
    oy: (containerH - rh) * 0.5,
    rw,
    rh,
  }
}

export function statusBadgeTone(code: string): 'ok' | 'warn' | 'neutral' {
  if (code === 'trained') return 'ok'
  if (['untrained', 'needs_retrain', 'stale', 'partial_trained'].includes(code)) return 'warn'
  return 'neutral'
}

export interface SelectionState {
  sessionId: string | null
  rowId: string | null
  stateFilter: ClipFilter
  movementFilter: string
}

export function resolveSelectionAfterBootstrap(
  sessions: readonly SessionView[],
  prevSessionId: string | null,
  prevRowId: string | null,
  prevStateFilter: ClipFilter,
  prevMovementFilter: string,
  decisions: ReadonlyMap<string, Decision>,
  relabels: ReadonlyMap<string, string>,
  preserveSelection: boolean,
): SelectionState {
  if (sessions.length === 0) {
    return {
      sessionId: null,
      rowId: null,
      stateFilter: 'all',
      movementFilter: 'all',
    }
  }
  if (preserveSelection && prevSessionId) {
    const kept = sessions.find((s) => s.session_id === prevSessionId)
    if (kept) {
      const movs = new Set(kept.rows.map((r) => effectiveMovement(r, relabels)))
      const nextMovFilter =
        prevMovementFilter === 'all' || movs.has(prevMovementFilter) ? prevMovementFilter : 'all'
      const keptRow = prevRowId ? kept.rows.find((r) => r.id === prevRowId) : undefined
      const nextRow =
        keptRow ?? kept.rows.find((r) => decisions.get(r.id) === 'pending') ?? kept.rows[0] ?? null
      return {
        sessionId: kept.session_id,
        rowId: nextRow?.id ?? null,
        stateFilter: prevStateFilter,
        movementFilter: nextMovFilter,
      }
    }
  }
  const firstWaiting = sessions.find((s) =>
    s.rows.some((r) => decisions.get(r.id) === 'pending'),
  )
  const target = firstWaiting ?? sessions[0]
  const nextRow =
    target.rows.find((r) => decisions.get(r.id) === 'pending') ?? target.rows[0] ?? null
  return {
    sessionId: target.session_id,
    rowId: nextRow?.id ?? null,
    stateFilter: 'all',
    movementFilter: 'all',
  }
}
