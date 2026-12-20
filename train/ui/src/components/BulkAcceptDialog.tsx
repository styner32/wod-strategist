import { useEffect, useId, useMemo, useRef, useState } from 'react'
import {
  bulkAcceptTargets,
  effectiveMovement,
  isBulkFlagged,
  isPredReview,
  isPredUnknown,
  isWarn,
} from '../lib/reviewLogic.ts'
import type { Decision, RowView } from '../types.ts'

interface BulkAcceptDialogProps {
  open: boolean
  snapshot: readonly RowView[]
  activeSessionRowIds: ReadonlySet<string>
  decisions: ReadonlyMap<string, Decision>
  relabels: ReadonlyMap<string, string>
  predClasses: ReadonlySet<string>
  brokenIds: ReadonlySet<string>
  onConfirm: (targets: RowView[]) => void
  onClose: () => void
}

export function BulkAcceptDialog({
  open,
  snapshot,
  activeSessionRowIds,
  decisions,
  relabels,
  predClasses,
  brokenIds,
  onConfirm,
  onClose,
}: BulkAcceptDialogProps) {
  const titleId = useId()
  const dialogRef = useRef<HTMLDialogElement>(null)
  const [skipFlagged, setSkipFlagged] = useState(true)

  useEffect(() => {
    const dlg = dialogRef.current
    if (!dlg) return
    if (open) {
      setSkipFlagged(true)
      if (!dlg.open) dlg.showModal()
    } else if (dlg.open) {
      dlg.close('')
    }
  }, [open])

  const stats = useMemo(() => {
    const counts = new Map<string, number>()
    let brokenCnt = 0
    let warnCnt = 0
    let predCnt = 0
    let unknownCnt = 0
    let flaggedCnt = 0
    for (const r of snapshot) {
      const m = effectiveMovement(r, relabels)
      counts.set(m, (counts.get(m) ?? 0) + 1)
      if (brokenIds.has(r.id)) {
        brokenCnt++
      } else if (isBulkFlagged(r, relabels, predClasses)) {
        flaggedCnt++
      }
      if (isWarn(r)) warnCnt++
      if (isPredReview(r, relabels, predClasses)) predCnt++
      if (isPredUnknown(r, relabels, predClasses)) unknownCnt++
    }
    const sorted = Array.from(counts.entries()).sort((a, b) => b[1] - a[1])
    const movText =
      sorted
        .slice(0, 5)
        .map(([m, c]) => `${m} ${c}`)
        .join(', ') + (sorted.length > 5 ? ` 외 ${sorted.length - 5}종` : '')
    return { brokenCnt, warnCnt, predCnt, unknownCnt, flaggedCnt, movText }
  }, [brokenIds, predClasses, relabels, snapshot])

  const targets = useMemo(
    () =>
      bulkAcceptTargets(
        snapshot,
        activeSessionRowIds,
        decisions,
        relabels,
        predClasses,
        brokenIds,
        skipFlagged,
      ),
    [activeSessionRowIds, brokenIds, decisions, predClasses, relabels, skipFlagged, snapshot],
  )

  const flagParts: string[] = []
  if (stats.brokenCnt) flagParts.push(`재생 실패 ${stats.brokenCnt}건`)
  if (stats.warnCnt) flagParts.push(`경고 ${stats.warnCnt}건`)
  if (stats.predCnt) flagParts.push(`AI 예측 불일치/저신뢰 ${stats.predCnt}건`)
  if (stats.unknownCnt) flagParts.push(`모델 미등록 동작 ${stats.unknownCnt}건`)

  const excludedParts: string[] = []
  if (stats.brokenCnt) excludedParts.push(`재생 실패 ${stats.brokenCnt}개`)
  if (skipFlagged && stats.flaggedCnt) {
    excludedParts.push(`경고·불일치/저신뢰·미등록 ${stats.flaggedCnt}개`)
  }

  return (
    <dialog
      ref={dialogRef}
      aria-labelledby={titleId}
      onClose={() => {
        const dlg = dialogRef.current
        const action = dlg?.returnValue ?? ''
        if (dlg) dlg.returnValue = ''
        if (action === 'confirm') {
          onConfirm(targets)
        }
        onClose()
      }}
      className="m-auto w-[calc(100%-24px)] max-w-[460px] rounded-2xl border border-[var(--line)] bg-white p-5 text-[var(--ink)] shadow-2xl"
    >
      <h1 id={titleId} className="m-0 mb-2 text-lg font-bold tracking-tight">
        표시된 대기 구간 일괄 채택
      </h1>
      <p className="my-1.5 text-[13px] text-[var(--sub)]">
        현재 필터의 대기 구간 {snapshot.length}개 ({stats.movText})
      </p>
      {flagParts.length > 0 && (
        <p className="my-1.5 text-[13px] text-[var(--amber)]">
          주의 항목 포함: {flagParts.join(' · ')}
        </p>
      )}
      <label className="my-3 flex cursor-pointer items-start gap-2 rounded-lg bg-[var(--wash)] p-2.5 text-[13px]">
        <input
          type="checkbox"
          checked={skipFlagged}
          onChange={(e) => setSkipFlagged(e.target.checked)}
          className="mt-1"
        />
        <span>경고 · AI 예측 불일치/저신뢰 · 미등록 동작 구간 제외하고 보류 유지 (권장)</span>
      </label>
      <p className="my-1.5 text-[13px] text-[var(--sub)]">
        실제 채택 대상: {targets.length}개
        {excludedParts.length > 0 ? ` (${excludedParts.join(' · ')} 보류 유지)` : ''}
      </p>
      <form method="dialog" className="mt-3.5 flex justify-end gap-2">
        <button
          value="cancel"
          autoFocus
          className="cursor-pointer rounded-lg border border-[var(--line)] bg-white px-3.5 py-2 text-xs font-semibold hover:bg-[var(--wash)]"
        >
          취소
        </button>
        <button
          value="confirm"
          disabled={targets.length === 0}
          className="cursor-pointer rounded-lg border border-[var(--ok)] bg-[var(--ok)] px-3.5 py-2 text-xs font-semibold text-white hover:brightness-95 disabled:cursor-default disabled:opacity-50"
        >
          {targets.length > 0 ? `${targets.length}개 일괄 채택` : '채택 대상 없음'}
        </button>
      </form>
    </dialog>
  )
}
