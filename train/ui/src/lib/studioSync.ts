import type {
  BootstrapResponse,
  ImportDecisionsRequest,
  ImportDecisionsResponse,
} from '../types.ts'
import type { createSaveQueue } from './saveQueue.ts'

export type SaveQueue = ReturnType<typeof createSaveQueue>

export interface ImportWithReloadArgs {
  parsed: ImportDecisionsRequest
  queue: SaveQueue
  importFn: (req: ImportDecisionsRequest) => Promise<ImportDecisionsResponse>
  confirmReplace: (conflicts: number) => boolean
  isConflictError: (err: unknown) => { isConflict: boolean; conflicts: number }
  isExplicitRejection?: (err: unknown) => boolean
  fetchBootstrapFn: () => Promise<BootstrapResponse>
  onImportCommitted: (resp: ImportDecisionsResponse, replaced: boolean) => void
  onImportUncertain?: (err: unknown) => void
  onBootstrapLoaded: (boot: BootstrapResponse, resp: ImportDecisionsResponse, replaced: boolean) => void
  onDesynced: (reason: string) => void
}

export async function runImportWithReload(args: ImportWithReloadArgs): Promise<void> {
  await args.queue.runExclusive(async () => {
    const handleUncertain = (err: unknown) => {
      const detail = err instanceof Error ? err.message : '알 수 없는 오류'
      args.onImportUncertain?.(err)
      args.onDesynced(
        `가져오기 응답을 확인하지 못해 서버 반영 여부가 불명확합니다: ${detail} · 최신 상태를 다시 불러올 때까지 편집·되돌리기·백업이 잠깁니다.`,
      )
    }

    let resp: ImportDecisionsResponse
    let replaced = false
    try {
      resp = await args.importFn({ ...args.parsed, replace: false })
    } catch (err) {
      const check = args.isConflictError(err)
      if (!check.isConflict) {
        if (args.isExplicitRejection?.(err)) {
          throw err
        }
        handleUncertain(err)
        return
      }
      if (!args.confirmReplace(check.conflicts)) {
        return
      }
      try {
        resp = await args.importFn({ ...args.parsed, replace: true })
        replaced = true
      } catch (replaceErr) {
        if (args.isExplicitRejection?.(replaceErr)) {
          throw replaceErr
        }
        handleUncertain(replaceErr)
        return
      }
    }

    // Clear stale undo immediately once the server commits the import, even if reload fails.
    args.onImportCommitted(resp, replaced)

    try {
      const boot = await args.fetchBootstrapFn()
      args.onBootstrapLoaded(boot, resp, replaced)
    } catch (err) {
      const detail = err instanceof Error ? err.message : '알 수 없는 오류'
      args.onDesynced(
        `가져오기 저장은 서버에 반영됐지만 최신 화면을 불러오지 못했습니다: ${detail} · 최신 상태를 다시 불러올 때까지 편집·되돌리기·백업이 잠깁니다.`,
      )
    }
  })
}

export interface DiscardAndReloadArgs {
  queue: SaveQueue
  fetchBootstrapFn: () => Promise<BootstrapResponse>
  onBeforeDiscard: () => void
  onBootstrapLoaded: (boot: BootstrapResponse) => void
  onDesynced: (reason: string) => void
}

export async function runDiscardAndReload(args: DiscardAndReloadArgs): Promise<void> {
  args.onBeforeDiscard()
  args.queue.discardPending()
  try {
    const boot = await args.fetchBootstrapFn()
    args.onBootstrapLoaded(boot)
  } catch (err) {
    const detail = err instanceof Error ? err.message : '알 수 없는 오류'
    args.onDesynced(
      `미저장 변경 사항을 폐기했지만 서버의 최신 판정을 불러오지 못했습니다: ${detail} · 최신 상태를 다시 불러올 때까지 편집·되돌리기·백업이 잠깁니다.`,
    )
  }
}
