export interface SaveQueueState {
  pendingCount: number
  lastSavedAt: number | null
  error: string | null
}

type TaskFn = () => Promise<void>

/**
 * Serializes async save mutations strictly in FIFO order so rapid keyboard actions
 * (A/X/P) never race or overwrite newer decisions with older requests.
 */
export function createSaveQueue(
  onStateChange: (state: SaveQueueState) => void,
  nowFn: () => number = () => Date.now(),
) {
  let queue: TaskFn[] = []
  let running = false
  let failedTask: TaskFn | null = null
  let state: SaveQueueState = {
    pendingCount: 0,
    lastSavedAt: null,
    error: null,
  }

  function emit(next: Partial<SaveQueueState>) {
    state = { ...state, ...next }
    onStateChange(state)
  }

  async function drain() {
    if (running) return
    running = true
    try {
      while (queue.length > 0) {
        const task = queue[0]
        try {
          await task()
          queue.shift()
          failedTask = null
          emit({
            pendingCount: queue.length,
            lastSavedAt: nowFn(),
            error: null,
          })
        } catch (err) {
          failedTask = task
          const message = err instanceof Error ? err.message : '저장에 실패했습니다.'
          emit({
            pendingCount: queue.length,
            error: message,
          })
          // Pause draining so FIFO order is preserved until retry() or next explicit flush.
          return
        }
      }
    } finally {
      running = false
    }
  }

  return {
    getState(): SaveQueueState {
      return state
    },
    enqueue(task: TaskFn): Promise<void> {
      queue.push(task)
      emit({ pendingCount: queue.length })
      if (failedTask) {
        return Promise.resolve()
      }
      return drain()
    },
    retry(): Promise<void> {
      if (!failedTask) {
        return drain()
      }
      emit({ error: null })
      return drain()
    },
    clearError() {
      if (state.error !== null) {
        emit({ error: null })
      }
    },
  }
}
