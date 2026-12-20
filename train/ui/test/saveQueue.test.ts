import assert from 'node:assert/strict'
import test from 'node:test'
import { createSaveQueue, type SaveQueueState } from '../src/lib/saveQueue.ts'

test('saveQueue runs mutations strictly in FIFO order', async () => {
  const order: string[] = []
  const states: SaveQueueState[] = []
  let releaseFirst!: () => void
  const firstGate = new Promise<void>((resolve) => {
    releaseFirst = resolve
  })

  const queue = createSaveQueue((s) => states.push(s), () => 1234)
  const p1 = queue.enqueue(async () => {
    order.push('start-1')
    await firstGate
    order.push('end-1')
  })
  const p2 = queue.enqueue(async () => {
    order.push('start-2')
    order.push('end-2')
  })

  await Promise.resolve()
  assert.deepEqual(order, ['start-1'])
  releaseFirst()
  await Promise.all([p1, p2])

  assert.deepEqual(order, ['start-1', 'end-1', 'start-2', 'end-2'])
  assert.equal(queue.getState().pendingCount, 0)
  assert.equal(queue.getState().lastSavedAt, 1234)
  assert.equal(queue.getState().error, null)
})

test('saveQueue pauses on error and retries failed task without dropping queued work', async () => {
  let attempts = 0
  const executed: string[] = []
  const queue = createSaveQueue(() => {}, () => 9999)

  await queue.enqueue(async () => {
    attempts++
    if (attempts === 1) throw new Error('locked')
    executed.push('first')
  })
  assert.equal(queue.getState().error, 'locked')
  assert.equal(queue.getState().pendingCount, 1)

  // Subsequent enqueue stays paused behind failed task to preserve FIFO ordering.
  await queue.enqueue(async () => {
    executed.push('second')
  })
  assert.deepEqual(executed, [])
  assert.equal(queue.getState().pendingCount, 2)

  await queue.retry()
  assert.deepEqual(executed, ['first', 'second'])
  assert.equal(queue.getState().pendingCount, 0)
  assert.equal(queue.getState().error, null)
  assert.equal(queue.getState().lastSavedAt, 9999)
})

test('saveQueue runExclusive blocks on unfinished work, serializes concurrent enqueue, and discardPending resets error', async () => {
  const order: string[] = []
  let releaseExcl!: () => void
  const exclGate = new Promise<void>((resolve) => {
    releaseExcl = resolve
  })
  const queue = createSaveQueue(() => {}, () => 5555)
  assert.equal(queue.hasUnfinished(), false)

  const exclPromise = queue.runExclusive(async () => {
    order.push('excl-start')
    await exclGate
    order.push('excl-end')
    return 'ok'
  })
  assert.equal(queue.hasUnfinished(), true)

  // Enqueue arriving while exclusive task runs waits until exclusive completes.
  const enqPromise = queue.enqueue(async () => {
    order.push('enq-after-excl')
  })
  await Promise.resolve()
  assert.deepEqual(order, ['excl-start'])

  releaseExcl()
  const res = await exclPromise
  assert.equal(res, 'ok')
  await enqPromise
  // Give kicked-off drain a tick.
  await new Promise((r) => setTimeout(r, 10))
  assert.deepEqual(order, ['excl-start', 'excl-end', 'enq-after-excl'])
  assert.equal(queue.hasUnfinished(), false)

  // Failed task blocks runExclusive until retry() or discardPending().
  await queue.enqueue(async () => {
    throw new Error('locked')
  })
  assert.equal(queue.hasUnfinished(), true)
  await assert.rejects(() => queue.runExclusive(async () => 'nope'), /미저장 변경 사항/)

  queue.discardPending()
  assert.equal(queue.hasUnfinished(), false)
  assert.equal(queue.getState().pendingCount, 0)
  assert.equal(queue.getState().error, null)

  // Throwing inside runExclusive does not poison the queue.
  await assert.rejects(
    () =>
      queue.runExclusive(async () => {
        throw new Error('boom')
      }),
    /boom/,
  )
  assert.equal(queue.hasUnfinished(), false)
})
