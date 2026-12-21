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
    hasUnfinished(): boolean {
      return running || queue.length > 0 || failedTask !== null
    },
    enqueue(task: TaskFn): Promise<void> {
      queue.push(task)
      emit({ pendingCount: queue.length })
      if (failedTask || running) {
        return Promise.resolve()
      }
      return drain()
    },
    async runExclusive<T>(fn: () => Promise<T>): Promise<T> {
      if (running || queue.length > 0 || failedTask !== null) {
        throw new Error('미저장 변경 사항 또는 저장 오류가 남아 있습니다. 먼저 저장을 완료하거나 재시도하세요.')
      }
      running = true
      try {
        return await fn()
      } finally {
        running = false
        if (queue.length > 0 && !failedTask) {
          void drain()
        }
      }
    },
    discardPending() {
      if (running) return
      queue = []
      failedTask = null
      emit({ pendingCount: 0, error: null })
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
