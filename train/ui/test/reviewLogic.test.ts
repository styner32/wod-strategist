import assert from 'node:assert/strict'
import test from 'node:test'
import {
  buildBulkAcceptMutation,
  buildBulkUndoMutation,
  bulkAcceptTargets,
  canonicalMovement,
  computeContainedRect,
  effectiveMovement,
  isRelabeled,
  isRest,
  nextAfterDecision,
  resolveSelectionAfterBootstrap,
  selectActiveAnchor,
} from '../src/lib/reviewLogic.ts'
import type { Decision, RowView, SessionView } from '../src/types.ts'

function makeRow(overrides: Partial<RowView> = {}): RowView {
  return {
    id: 'r1',
    movement: 'Squat',
    original_movement: 'Squat',
    relabeled: false,
    clip: 'sessions/s1/clips/r1.mp4',
    decision: 'pending',
    black_frames_10fps: 0,
    start_sec: 1.0,
    end_sec: 2.5,
    sample_kind: 'rep',
    clip_start_sec: 0.5,
    clip_end_sec: 3.0,
    core_offset_start: 0.5,
    core_offset_end: 2.0,
    confirmation_status: 'confirmed_exact',
    tracking_boxes: 2,
    rest_source: '',
    has_sensor: true,
    anchors: [],
    qa_preview: '',
    pred_movement: 'Squat',
    pred_conf: 0.94,
    pred_top2: 'Deadlift',
    pred_top2_conf: 0.06,
    pred_trained: false,
    ...overrides,
  }
}

test('effectiveMovement, isRelabeled, and isRest handle relabels cleanly', () => {
  const r = makeRow({ id: 'a', movement: 'Squat', original_movement: 'Squat', sample_kind: 'rep' })
  const relabels = new Map<string, string>([['a', 'Rest']])
  assert.equal(effectiveMovement(r, relabels), 'Rest')
  assert.equal(isRelabeled(r, relabels), true)
  assert.equal(isRest(r, relabels), true)

  const same = new Map<string, string>([['a', 'Squat']])
  assert.equal(isRelabeled(r, same), false)
  assert.equal(isRest(r, same), false)

  // C01: resetting a Rest relabel back to Squat keeps isRest false even when stored sample_kind is 'rest'.
  const staleRestKind = makeRow({ id: 'sr', movement: 'Squat', original_movement: 'Squat', sample_kind: 'rest' })
  assert.equal(isRest(staleRestKind, new Map()), false)
})

test('bulkAcceptTargets enforces broken, incomplete, unknown, mismatch, and session scoping', () => {
  const clean = makeRow({ id: 'clean' })
  const broken = makeRow({ id: 'broken' })
  const incomplete = makeRow({ id: 'incomplete', confirmation_status: 'confirmed_incomplete' })
  const unknown = makeRow({ id: 'unknown', movement: 'Box Jump', original_movement: 'Box Jump' })
  const mismatch = makeRow({ id: 'mismatch', pred_movement: 'Deadlift', pred_conf: 0.9 })
  const otherSession = makeRow({ id: 'other' })

  const rows = [clean, broken, incomplete, unknown, mismatch, otherSession]
  const activeIds = new Set(['clean', 'broken', 'incomplete', 'unknown', 'mismatch'])
  const decisions = new Map<string, Decision>(rows.map((r) => [r.id, 'pending']))
  const relabels = new Map<string, string>()
  const predClasses = new Set(['Squat', 'Deadlift'])
  const brokenIds = new Set(['broken'])

  const safeTargets = bulkAcceptTargets(rows, activeIds, decisions, relabels, predClasses, brokenIds, true)
  assert.deepEqual(
    safeTargets.map((r) => r.id),
    ['clean'],
  )

  const uncheckedTargets = bulkAcceptTargets(rows, activeIds, decisions, relabels, predClasses, brokenIds, false)
  assert.deepEqual(
    uncheckedTargets.map((r) => r.id),
    ['clean', 'incomplete', 'unknown', 'mismatch'],
  )
})

test('nextAfterDecision advances across clips and skips hidden filtered sessions', () => {
  const r1 = makeRow({ id: 'r1' })
  const r2 = makeRow({ id: 'r2' })
  const rHidden = makeRow({ id: 'rh' })
  const r3 = makeRow({ id: 'r3' })
  const sessions: SessionView[] = [
    {
      session_id: 's1', day: '2026-12-18', title: 'S1', sort: 3, source: 'history',
      status: 'ready', count: 2, note: '', rows: [r1, r2], train_status_code: 'needs_review', train_status_label: '',
    },
    {
      session_id: 's_hidden', day: '2026-12-17', title: 'Hidden', sort: 2, source: 'history',
      status: 'ready', count: 1, note: '', rows: [rHidden], train_status_code: 'needs_review', train_status_label: '',
    },
    {
      session_id: 's2', day: '2026-12-16', title: 'S2', sort: 1, source: 'history',
      status: 'ready', count: 1, note: '', rows: [r3], train_status_code: 'needs_review', train_status_label: '',
    },
  ]
  const decisions = new Map<string, Decision>([['r1', 'accept'], ['r2', 'pending'], ['rh', 'pending'], ['r3', 'pending']])
  assert.deepEqual(
    nextAfterDecision([r1, r2], 'r1', 'all', sessions, [0, 2], 0, decisions),
    { nextRowId: 'r2', nextSessionIndex: null },
  )
  decisions.set('r2', 'reject')
  // C03: skips hidden index 1 and jumps directly to visible index 2.
  assert.deepEqual(
    nextAfterDecision([r1, r2], 'r2', 'all', sessions, [0, 2], 0, decisions),
    { nextRowId: null, nextSessionIndex: 2 },
  )
})

test('selectActiveAnchor and computeContainedRect match overlay geometry', () => {
  const anchors = [
    { t: 1.0, box_2d: [0, 0, 100, 100], confidence: 0.9 },
    { t: 2.0, box_2d: [10, 10, 200, 200], confidence: 0.9 },
  ]
  assert.equal(selectActiveAnchor(anchors, 1.8)?.t, 2.0)
  const fallback = [{ t: 8.0, box_2d: [0, 0, 100, 100], confidence: 0.8, nearest: true }]
  assert.equal(selectActiveAnchor(fallback, 0.2)?.nearest, true)

  const rect = computeContainedRect(400, 200, 100, 100)
  assert.deepEqual(rect, { ox: 100, oy: 0, rw: 200, rh: 200 })
  assert.equal(computeContainedRect(0, 200, 100, 100), null)
})

test('buildBulkAcceptMutation and buildBulkUndoMutation build payloads synchronously and dedupe', () => {
  const r1 = makeRow({ id: 'r1' })
  const r2 = makeRow({ id: 'r2' })
  const current = new Map<string, Decision>([['r1', 'pending'], ['r2', 'reject']])
  const { payload, undoEntries } = buildBulkAcceptMutation([r1, r2, r1], current)
  assert.deepEqual(payload, { r1: 'accept', r2: 'accept' })
  assert.deepEqual(undoEntries, [['r1', 'pending'], ['r2', 'reject']])

  const undoPayload = buildBulkUndoMutation(undoEntries)
  assert.deepEqual(undoPayload, { r1: 'pending', r2: 'reject' })

  const empty = buildBulkAcceptMutation([], current)
  assert.deepEqual(empty.payload, {})
  assert.deepEqual(empty.undoEntries, [])
})

test('E02: canonicalMovement normalizes Rest variants while preserving original_movement', () => {
  assert.equal(canonicalMovement('휴식'), 'Rest')
  assert.equal(canonicalMovement('rest'), 'Rest')
  assert.equal(canonicalMovement('  REST '), 'Rest')
  assert.equal(canonicalMovement('Squat'), 'Squat')
  const r = makeRow({ id: 'r1', movement: 'Squat', original_movement: 'Squat' })
  const rel = new Map([['r1', '휴식']])
  assert.equal(effectiveMovement(r, rel), 'Rest')
  assert.equal(isRelabeled(r, rel), true)
  const restRow = makeRow({ id: 'r2', movement: 'Rest', original_movement: 'Rest' })
  assert.equal(isRelabeled(restRow, new Map([['r2', '휴식']])), false)
})

test('E06: resolveSelectionAfterBootstrap preserves session/row by ID and resets invalid movement filter', () => {
  const sA: SessionView = {
    session_id: 'sA', day: '2026-12-10', title: 'A', sort: 1, source: 'history', status: 'ready', count: 1, note: '',
    rows: [makeRow({ id: 'a1', movement: 'Squat', original_movement: 'Squat' })],
    train_status_code: '', train_status_label: '',
  }
  const sB: SessionView = {
    session_id: 'sB', day: '2026-12-11', title: 'B', sort: 2, source: 'history', status: 'ready', count: 1, note: '',
    rows: [makeRow({ id: 'b1', movement: 'Deadlift', original_movement: 'Deadlift' })],
    train_status_code: '', train_status_label: '',
  }
  const dec = new Map<string, Decision>([['a1', 'accept'], ['b1', 'pending']])
  const rel = new Map<string, string>()

  // Prepending a new session keeps sA / a1 selected when preserveSelection=true.
  const kept = resolveSelectionAfterBootstrap([sB, sA], 'sA', 'a1', 'all', 'Squat', dec, rel, true)
  assert.equal(kept.sessionId, 'sA')
  assert.equal(kept.rowId, 'a1')
  assert.equal(kept.movementFilter, 'Squat')

  // Switching to sB (preserveSelection=false) resets movement filter so Deadlift is visible.
  const switched = resolveSelectionAfterBootstrap([sB, sA], 'sA', 'a1', 'all', 'Squat', dec, rel, false)
  assert.equal(switched.sessionId, 'sB')
  assert.equal(switched.rowId, 'b1')
  assert.equal(switched.movementFilter, 'all')
})
