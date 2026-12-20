import assert from 'node:assert/strict'
import test from 'node:test'
import { buildBulkAcceptMutation, buildBulkUndoMutation } from '../src/lib/reviewLogic.ts'
import { createSaveQueue } from '../src/lib/saveQueue.ts'
import type { Decision, RowView } from '../src/types.ts'

function row(id: string): RowView {
  return {
    id,
    movement: 'Squat',
    original_movement: 'Squat',
    relabeled: false,
    clip: `sessions/s1/clips/${id}.mp4`,
    decision: 'pending',
    black_frames_10fps: 0,
    start_sec: 0,
    end_sec: 1,
    sample_kind: 'rep',
    clip_start_sec: 0,
    clip_end_sec: 1,
    core_offset_start: 0,
    core_offset_end: 1,
    confirmation_status: 'confirmed_exact',
    tracking_boxes: 1,
    rest_source: '',
    has_sensor: false,
    anchors: [],
    qa_preview: '',
    pred_movement: '',
    pred_top2: '',
    pred_trained: false,
  }
}

test('D01: bulk accept and undo serialize non-empty payloads synchronously even when queue is idle or busy', async () => {
  const sent: Array<Record<string, Decision>> = []
  let releaseFirst!: () => void
  const gate = new Promise<void>((resolve) => {
    releaseFirst = resolve
  })
  const queue = createSaveQueue(() => {})

  // Simulate React 19 lazy state updater: payload must already be filled before enqueue executes.
  const decisions = new Map<string, Decision>([['a', 'pending'], ['b', 'pending']])
  const { payload, undoEntries } = buildBulkAcceptMutation([row('a'), row('b')], decisions)
  assert.deepEqual(payload, { a: 'accept', b: 'accept' })

  const p1 = queue.enqueue(async () => {
    await gate
    sent.push(JSON.parse(JSON.stringify(payload)) as Record<string, Decision>)
  })

  const undoPayload = buildBulkUndoMutation(undoEntries)
  assert.deepEqual(undoPayload, { a: 'pending', b: 'pending' })
  const p2 = queue.enqueue(async () => {
    sent.push(JSON.parse(JSON.stringify(undoPayload)) as Record<string, Decision>)
  })

  releaseFirst()
  await Promise.all([p1, p2])
  assert.deepEqual(sent, [
    { a: 'accept', b: 'accept' },
    { a: 'pending', b: 'pending' },
  ])
})

test('D02: failed save (423) blocks import until retried or discarded so retry never overwrites imported decisions', async () => {
  const server = new Map<string, Decision>([['r1', 'pending']])
  let lockFail = true
  const queue = createSaveQueue(() => {})

  // Initial accept fails with 423 Locked.
  await queue.enqueue(async () => {
    if (lockFail) throw new Error('423 Locked')
    server.set('r1', 'accept')
  })
  assert.equal(server.get('r1'), 'pending')
  assert.equal(queue.getState().error, '423 Locked')

  // Import attempt while failed save is pending must be refused.
  await assert.rejects(
    () =>
      queue.runExclusive(async () => {
        server.set('r1', 'reject')
      }),
    /미저장 변경 사항/,
  )
  assert.equal(server.get('r1'), 'pending')

  // Case 1: retry succeeds -> import then overwrites cleanly with final state consistent.
  lockFail = false
  await queue.retry()
  assert.equal(server.get('r1'), 'accept')
  await queue.runExclusive(async () => {
    server.set('r1', 'reject')
  })
  assert.equal(server.get('r1'), 'reject')

  // Case 2: failed save -> discardPending -> reload/import leaves server value untouched by discarded accept.
  lockFail = true
  await queue.enqueue(async () => {
    if (lockFail) throw new Error('423 Locked')
    server.set('r1', 'accept')
  })
  queue.discardPending()
  lockFail = false
  await queue.runExclusive(async () => {
    server.set('r1', 'reject')
  })
  await queue.retry()
  assert.equal(server.get('r1'), 'reject')
})
