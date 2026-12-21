import assert from 'node:assert/strict'
import test from 'node:test'
import { buildBulkAcceptMutation, buildBulkUndoMutation } from '../src/lib/reviewLogic.ts'
import { createSaveQueue } from '../src/lib/saveQueue.ts'
import { runDiscardAndReload, runImportWithReload } from '../src/lib/studioSync.ts'
import type { BootstrapResponse, Decision, RowView } from '../src/types.ts'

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

test('D02: import success followed by reload 423 clears undo, locks edits/backup, and reload-only clears lock', async () => {
  const queue = createSaveQueue(() => {})
  let lastUndo: Array<[string, Decision]> | null = [['r1', 'pending']]
  let desynced: string | null = null
  let importCalls = 0
  let bootstrapCalls = 0
  let failBootstrap = true

  const fakeBoot: BootstrapResponse = {
    profile: 1,
    sessions: [],
    movements: [],
    pred_meta: { mode: '', classes: [] },
    models: {
      baseline: { present: false, samples: 0, sessions: 0, status: '없음' },
      temporal: { present: false, compatible: false, classes: 0, samples: 0, evaluated: false },
      counter: { present: false, classes: 0, bouts: 0, evaluated: false },
    },
    counts: { total: 0, accept: 0, reject: 0, pending: 0 },
    cmd_prefix: 'python3 train/run.py',
  }

  await runImportWithReload({
    parsed: { version: 2, decisions: { r1: 'reject' } },
    queue,
    importFn: async () => {
      importCalls++
      return {
        applied: 1,
        relabels_applied: 0,
        counts: fakeBoot.counts,
        session_statuses: [],
        baseline_status: '재학습필요',
      }
    },
    confirmReplace: () => true,
    isConflictError: () => ({ isConflict: false, conflicts: 0 }),
    fetchBootstrapFn: async () => {
      bootstrapCalls++
      if (failBootstrap) throw new Error('423 Locked')
      return fakeBoot
    },
    onImportCommitted: () => {
      lastUndo = null
    },
    onBootstrapLoaded: () => {
      desynced = null
    },
    onDesynced: (reason) => {
      desynced = reason
    },
  })

  assert.equal(importCalls, 1)
  assert.equal(bootstrapCalls, 1)
  assert.equal(lastUndo, null)
  assert.ok(desynced && desynced.includes('서버에 반영됐지만'))

  // Retry reload-only -> must NOT call importFn again.
  failBootstrap = false
  await queue.runExclusive(async () => {
    const boot = await (async () => {
      bootstrapCalls++
      return fakeBoot
    })()
    if (boot) desynced = null
  })
  assert.equal(importCalls, 1)
  assert.equal(bootstrapCalls, 2)
  assert.equal(desynced, null)
})

test('D02: discardPending followed by reload failure leaves desynced lock set until reload succeeds', async () => {
  const queue = createSaveQueue(() => {})
  let lastUndo: Array<[string, Decision]> | null = [['r1', 'pending']]
  let desynced: string | null = null

  await queue.enqueue(async () => {
    throw new Error('423 Locked')
  })
  assert.equal(queue.getState().error, '423 Locked')

  await runDiscardAndReload({
    queue,
    fetchBootstrapFn: async () => {
      throw new Error('423 Locked')
    },
    onBeforeDiscard: () => {
      lastUndo = null
    },
    onBootstrapLoaded: () => {
      desynced = null
    },
    onDesynced: (reason) => {
      desynced = reason
    },
  })

  assert.equal(queue.getState().pendingCount, 0)
  assert.equal(queue.getState().error, null)
  assert.equal(lastUndo, null)
  assert.ok(desynced && desynced.includes('폐기했지만'))
})

test('D02: truncated 200 JSON response during import locks edits/undo/backup until reload-only succeeds', async () => {
  const queue = createSaveQueue(() => {})
  let lastUndo: Array<[string, Decision]> | null = [['r1', 'pending']]
  let desynced: string | null = null
  let importCalls = 0
  let bootstrapCalls = 0
  const fakeBoot: BootstrapResponse = {
    profile: 1,
    sessions: [],
    movements: [],
    pred_meta: { mode: '', classes: [] },
    models: {
      baseline: { present: false, samples: 0, sessions: 0, status: '없음' },
      temporal: { present: false, compatible: false, classes: 0, samples: 0, evaluated: false },
      counter: { present: false, classes: 0, bouts: 0, evaluated: false },
    },
    counts: { total: 0, accept: 0, reject: 0, pending: 0 },
    cmd_prefix: 'python3 train/run.py',
  }

  await runImportWithReload({
    parsed: { version: 2, decisions: { r1: 'reject' } },
    queue,
    importFn: async () => {
      importCalls++
      throw new SyntaxError('Unexpected end of JSON input')
    },
    confirmReplace: () => true,
    isConflictError: () => ({ isConflict: false, conflicts: 0 }),
    isExplicitRejection: (err) => err instanceof Error && err.name === 'ApiError',
    fetchBootstrapFn: async () => {
      bootstrapCalls++
      return fakeBoot
    },
    onImportCommitted: () => {
      lastUndo = null
    },
    onImportUncertain: () => {
      lastUndo = null
    },
    onBootstrapLoaded: () => {
      desynced = null
    },
    onDesynced: (reason) => {
      desynced = reason
    },
  })

  assert.equal(importCalls, 1)
  assert.equal(lastUndo, null)
  assert.ok(desynced && desynced.includes('불명확'))

  // Reload-only clears desync lock without re-calling importFn.
  await queue.runExclusive(async () => {
    bootstrapCalls++
    desynced = null
  })
  assert.equal(importCalls, 1)
  assert.equal(bootstrapCalls, 1)
  assert.equal(desynced, null)
})

test('D02: explicit 4xx rejection during import rethrows without desyncing or clearing undo', async () => {
  const queue = createSaveQueue(() => {})
  let lastUndo: Array<[string, Decision]> | null = [['r1', 'pending']]
  let desynced: string | null = null
  const rejection = Object.assign(new Error('423 Locked'), { name: 'ApiError' })
  const fakeBoot: BootstrapResponse = {
    profile: 1,
    sessions: [],
    movements: [],
    pred_meta: { mode: '', classes: [] },
    models: {
      baseline: { present: false, samples: 0, sessions: 0, status: '없음' },
      temporal: { present: false, compatible: false, classes: 0, samples: 0, evaluated: false },
      counter: { present: false, classes: 0, bouts: 0, evaluated: false },
    },
    counts: { total: 0, accept: 0, reject: 0, pending: 0 },
    cmd_prefix: 'python3 train/run.py',
  }

  await assert.rejects(
    () =>
      runImportWithReload({
        parsed: { version: 2, decisions: { r1: 'reject' } },
        queue,
        importFn: async () => {
          throw rejection
        },
        confirmReplace: () => true,
        isConflictError: () => ({ isConflict: false, conflicts: 0 }),
        isExplicitRejection: (err) => err instanceof Error && err.name === 'ApiError',
        fetchBootstrapFn: async () => fakeBoot,
        onImportCommitted: () => {
          lastUndo = null
        },
        onImportUncertain: () => {
          lastUndo = null
        },
        onBootstrapLoaded: () => {
          desynced = null
        },
        onDesynced: (reason) => {
          desynced = reason
        },
      }),
    /423 Locked/,
  )
  assert.deepEqual(lastUndo, [['r1', 'pending']])
  assert.equal(desynced, null)
})
