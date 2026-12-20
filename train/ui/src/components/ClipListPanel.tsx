import { useEffect, useId, useRef } from 'react'
import {
  DECISION_LABELS,
  REST_SOURCE_LABELS,
  effectiveMovement,
  formatPeriod,
  hasPred,
  isPredKnown,
  isPredLowConf,
  isPredMismatch,
  isRelabeled,
  isRest,
  rowNumberLabel,
} from '../lib/reviewLogic.ts'
import type { ClipFilter, Decision, RowView, SessionView } from '../types.ts'

interface ClipListPanelProps {
  session: SessionView | null
  filtered: readonly RowView[]
  activeRowId: string | null
  stateFilter: ClipFilter
  movementFilter: string
  movementsInSession: readonly string[]
  decisions: ReadonlyMap<string, Decision>
  relabels: ReadonlyMap<string, string>
  predClasses: ReadonlySet<string>
  brokenIds: ReadonlySet<string>
  bulkPendingCount: number
  hasBulkUndo: boolean
  editBlocked?: boolean
  onStateFilterChange: (value: ClipFilter) => void
  onMovementFilterChange: (value: string) => void
  onSelectRow: (rowId: string) => void
  onOpenBulkDialog: () => void
  onUndoBulk: () => void
}

export function ClipListPanel({
  session,
  filtered,
  activeRowId,
  stateFilter,
  movementFilter,
  movementsInSession,
  decisions,
  relabels,
  predClasses,
  brokenIds,
  bulkPendingCount,
  hasBulkUndo,
  editBlocked = false,
  onStateFilterChange,
  onMovementFilterChange,
  onSelectRow,
  onOpenBulkDialog,
  onUndoBulk,
}: ClipListPanelProps) {
  const stateId = useId()
  const movId = useId()
  const listRef = useRef<HTMLDivElement>(null)

  useEffect(() => {
    const outer = listRef.current
    if (!outer) return
    const activeBtn = outer.querySelector<HTMLElement>('[aria-current="true"]')
    if (!activeBtn) return
    const outerRect = outer.getBoundingClientRect()
    const innerRect = activeBtn.getBoundingClientRect()
    if (innerRect.top < outerRect.top || innerRect.bottom > outerRect.bottom) {
      outer.scrollTop += innerRect.top - outerRect.top - outerRect.height / 2 + innerRect.height / 2
    }
  }, [activeRowId, filtered.length])

  const rowIndexMap = new Map<string, number>()
  session?.rows.forEach((r, i) => rowIndexMap.set(r.id, i))

  return (
    <aside className="rounded-2xl border border-[var(--line)] bg-white p-4 min-w-0">
      <div className="flex items-center justify-between">
        <h2 className="text-[17px] font-bold tracking-tight">반복 구간</h2>
      </div>

      <div className="mt-2 flex flex-wrap gap-1.5">
        <label htmlFor={stateId} className="sr-only">판정 기준</label>
        <select
          id={stateId}
          value={stateFilter}
          onChange={(e) => {
            onStateFilterChange(e.target.value as ClipFilter)
            e.target.blur()
          }}
          className="min-w-[110px] flex-1 rounded-lg border border-[var(--line)] bg-white px-2 py-1.5 text-xs text-[var(--ink)]"
        >
          <option value="all">전체 판정</option>
          <option value="pending">미검토 · 보류</option>
          <option value="accept">채택</option>
          <option value="reject">제외</option>
          <option value="rest">휴식 구간만</option>
          <option value="warn">경고 · 불일치만</option>
          <option value="pred_mismatch">AI 예측 불일치 · 저신뢰</option>
          <option value="relabeled">종목 교정됨</option>
        </select>

        <label htmlFor={movId} className="sr-only">동작 필터</label>
        <select
          id={movId}
          value={movementFilter}
          onChange={(e) => {
            onMovementFilterChange(e.target.value)
            e.target.blur()
          }}
          className="min-w-[110px] flex-1 rounded-lg border border-[var(--line)] bg-white px-2 py-1.5 text-xs text-[var(--ink)]"
        >
          <option value="all">전체 동작</option>
          {movementsInSession.map((m) => (
            <option key={m} value={m}>
              {m}
            </option>
          ))}
        </select>
      </div>

      <div className="mt-2 flex flex-wrap gap-1.5">
        <button
          type="button"
          disabled={editBlocked || bulkPendingCount === 0}
          onClick={onOpenBulkDialog}
          className="min-w-[110px] flex-1 cursor-pointer rounded-lg border border-[var(--line)] bg-white px-2.5 py-1.5 text-xs font-semibold hover:bg-[var(--wash)] disabled:cursor-default disabled:opacity-50"
        >
          {bulkPendingCount > 0 ? `대기 일괄 채택 (${bulkPendingCount})` : '대기 일괄 채택'}
        </button>
        {hasBulkUndo && (
          <button
            type="button"
            disabled={editBlocked}
            onClick={onUndoBulk}
            className="min-w-[100px] flex-1 cursor-pointer rounded-lg border border-[var(--line)] bg-white px-2.5 py-1.5 text-xs font-semibold hover:bg-[var(--wash)] disabled:cursor-default disabled:opacity-50"
          >
            일괄 되돌리기
          </button>
        )}
      </div>

      <p className="mt-2 text-xs text-[var(--sub)]">
        {session
          ? `${session.day} · ${session.title || session.session_id} · ${filtered.length}개 표시`
          : '표시할 운동 기록이 없습니다.'}
      </p>
      {session?.note && <p className="mt-1 text-xs text-[var(--sub)]">{session.note}</p>}

      <div ref={listRef} className="mt-3 max-h-[clamp(270px,60vh,720px)] overflow-auto">
        {filtered.map((r) => {
          const decision = decisions.get(r.id) ?? 'pending'
          const active = r.id === activeRowId
          const idx = rowIndexMap.get(r.id) ?? 0
          const eff = effectiveMovement(r, relabels)
          const subParts = [formatPeriod(r)]
          if (r.confirmation_status === 'rest_override') subParts.push('⚠ 휴식 교정됨')
          else if (r.confirmation_status === 'confirmed_movement_mismatch') subParts.push('⚠ 동작 불일치')
          else if (r.confirmation_status === 'confirmed_incomplete') subParts.push('⚠ 미완료')
          else if (r.confirmation_status === 'confirmed_count_mismatch') subParts.push('횟수 불일치')
          else if (r.confirmation_status === 'confirmed_exact') subParts.push('확정 일치')
          else if (isRest(r, relabels) && REST_SOURCE_LABELS[r.rest_source]) subParts.push(REST_SOURCE_LABELS[r.rest_source])
          if (Number(r.tracking_boxes) === 0) subParts.push('앵커없음')
          if (brokenIds.has(r.id)) subParts.push('⚠ 재생실패')

          const toneClass =
            decision === 'accept'
              ? 'text-[var(--ok)]'
              : decision === 'reject'
                ? 'text-[var(--no)]'
                : 'text-[var(--ink)]'

          return (
            <button
              key={r.id}
              type="button"
              title={r.id}
              aria-current={active ? 'true' : undefined}
              onClick={() => onSelectRow(r.id)}
              className={`mb-1 grid w-full cursor-pointer grid-cols-[auto_minmax(0,1fr)_auto] items-center gap-2 rounded-lg border px-2 py-2 text-left text-[13px] transition-colors ${
                active
                  ? 'border-[#a8bff0] bg-[#e9f0ff] text-[#173b82]'
                  : 'border-transparent hover:bg-[var(--wash)]'
              }`}
            >
              <strong className="font-mono text-xs font-semibold">{rowNumberLabel(idx)}</strong>
              <span className="min-w-0">
                <span className="inline">{isRest(r, relabels) ? 'Rest' : eff}</span>
                {isRelabeled(r, relabels) && (
                  <span className="ml-1 inline-block rounded-full bg-[#fff0db] px-1.5 py-px text-[11px] font-bold text-[var(--amber)]">
                    교정
                  </span>
                )}
                {hasPred(r) && (() => {
                  const pct = Math.round(Number(r.pred_conf) * 100)
                  if (isPredMismatch(r, relabels, predClasses)) {
                    return (
                      <span className="ml-1 inline-block rounded-full bg-[#fdeae6] px-1.5 py-px text-[11px] font-bold text-[var(--no)]">
                        ⚠ TCN: {r.pred_movement} {pct}%
                      </span>
                    )
                  }
                  if (!isPredKnown(r, relabels, predClasses)) {
                    return (
                      <span className="ml-1 inline-block rounded-full bg-[var(--wash)] px-1.5 py-px text-[11px] font-bold text-[var(--sub)]">
                        TCN 미등록
                      </span>
                    )
                  }
                  if (isPredLowConf(r)) {
                    return (
                      <span className="ml-1 inline-block rounded-full bg-[#fff0db] px-1.5 py-px text-[11px] font-bold text-[var(--amber)]">
                        TCN {pct}%
                      </span>
                    )
                  }
                  return (
                    <span className="ml-1 inline-block rounded-full bg-[#e1f3ec] px-1.5 py-px text-[11px] font-bold text-[var(--ok)]">
                      TCN {pct}%
                    </span>
                  )
                })()}
                <small className="mt-0.5 block text-xs text-[var(--sub)]">{subParts.join(' · ')}</small>
              </span>
              <span className={`text-xs font-semibold ${toneClass}`}>{DECISION_LABELS[decision]}</span>
            </button>
          )
        })}
      </div>
    </aside>
  )
}
