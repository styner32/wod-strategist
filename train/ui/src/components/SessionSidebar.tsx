import { useEffect, useId, useRef } from 'react'
import { statusBadgeTone } from '../lib/reviewLogic.ts'
import type { CountsSummary, Decision, ModelSummary, SessionFilter, SessionView } from '../types.ts'

interface SessionSidebarProps {
  sessions: readonly SessionView[]
  visibleIndices: readonly number[]
  activeSessionIndex: number
  sessionFilter: SessionFilter
  counts: CountsSummary
  models: ModelSummary
  decisions: ReadonlyMap<string, Decision>
  onFilterChange: (filter: SessionFilter) => void
  onSelectSession: (index: number) => void
}

function badgeClasses(tone: 'ok' | 'warn' | 'neutral'): string {
  if (tone === 'ok') return 'bg-[#e1f3ec] text-[var(--ok)]'
  if (tone === 'warn') return 'bg-[#fff0db] text-[var(--amber)]'
  return 'bg-[var(--wash)] text-[var(--sub)]'
}

export function SessionSidebar({
  sessions,
  visibleIndices,
  activeSessionIndex,
  sessionFilter,
  counts,
  models,
  decisions,
  onFilterChange,
  onSelectSession,
}: SessionSidebarProps) {
  const filterId = useId()
  const mobileSelectId = useId()
  const listRef = useRef<HTMLDivElement>(null)
  const reviewed = counts.accept + counts.reject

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
  }, [activeSessionIndex, visibleIndices])

  return (
    <aside className="rounded-2xl border border-[var(--line)] bg-white p-4 min-w-0">
      <div className="flex items-center justify-between gap-2">
        <h2 className="text-[17px] font-bold tracking-tight">운동 기록</h2>
        <b className="text-xs text-[var(--ink)]">{reviewed} / {counts.total} 검토</b>
      </div>

      <progress
        aria-label="전체 검수 진행률"
        className="my-2 block h-2 w-full accent-[var(--ok)]"
        value={reviewed}
        max={counts.total || 1}
      />

      <div className="flex justify-between gap-2 text-xs">
        <span className="text-[var(--ok)]">채택 <b>{counts.accept}</b></span>
        <span className="text-[var(--no)]">제외 <b>{counts.reject}</b></span>
        <span>대기 <b>{counts.pending}</b></span>
      </div>

      <div className="mt-3 flex flex-wrap gap-1.5 text-[11px]">
        <span className={`rounded-full px-2 py-0.5 font-semibold ${models.baseline.status === '최신' ? 'bg-[#e1f3ec] text-[var(--ok)]' : 'bg-[#fff0db] text-[var(--amber)]'}`}>
          기본 · {models.baseline.status}
        </span>
        {models.temporal.present && (
          <span
            className={`rounded-full px-2 py-0.5 font-semibold ${
              !models.temporal.compatible
                ? 'bg-[#fdeae6] text-[var(--no)]'
                : models.temporal.eval_needs_refresh
                  ? 'bg-[#fff0db] text-[var(--amber)]'
                  : 'bg-[#e9f0ff] text-[#173b82]'
            }`}
          >
            {models.temporal.compatible
              ? models.temporal.eval_needs_refresh
                ? 'TCN · 재평가 필요'
                : models.temporal.evaluated && models.temporal.macro_f1 !== undefined
                  ? `TCN · F1 ${models.temporal.macro_f1.toFixed(2)}`
                  : `TCN · ${models.temporal.classes}종`
              : 'TCN · 구버전'}
          </span>
        )}
        {models.counter.present && (
          <span className="rounded-full bg-[var(--wash)] px-2 py-0.5 font-semibold text-[var(--sub)]">
            {models.counter.evaluated && models.counter.rep_mae !== undefined
              ? `카운터 · MAE ${models.counter.rep_mae.toFixed(2)}`
              : `카운터 · ${models.counter.bouts}구간`}
          </span>
        )}
      </div>

      <div className="mt-3">
        <label htmlFor={filterId} className="sr-only">세션 필터</label>
        <select
          id={filterId}
          value={sessionFilter}
          onChange={(e) => {
            onFilterChange(e.target.value as SessionFilter)
            e.target.blur()
          }}
          className="w-full rounded-lg border border-[var(--line)] bg-white px-2.5 py-1.5 text-xs text-[var(--ink)]"
        >
          <option value="all">전체 세션</option>
          <option value="waiting">미검수 남음</option>
          <option value="untrained">미학습 · 재학습필요</option>
          <option value="trained">학습완료</option>
          <option value="warn">경고 포함</option>
          <option value="pred_mismatch">AI 예측 불일치 · 저신뢰</option>
        </select>
      </div>

      <div className="mt-2 lg:hidden">
        <label htmlFor={mobileSelectId} className="sr-only">운동 기록 선택</label>
        <select
          id={mobileSelectId}
          disabled={visibleIndices.length === 0}
          value={visibleIndices.includes(activeSessionIndex) ? String(activeSessionIndex) : ''}
          onChange={(e) => {
            if (e.target.value !== '') onSelectSession(Number(e.target.value))
            e.target.blur()
          }}
          className="w-full rounded-lg border border-[var(--line)] bg-white px-2.5 py-2 text-xs text-[var(--ink)] disabled:opacity-50"
        >
          {visibleIndices.map((idx) => {
            const s = sessions[idx]
            const waitCnt = s.rows.filter((r) => decisions.get(r.id) === 'pending').length
            const progress = s.rows.length ? `${s.rows.length - waitCnt} / ${s.rows.length} 검토` : '구간 없음'
            return (
              <option key={s.session_id} value={String(idx)}>
                {s.day} · {s.title || s.session_id} · {progress}{s.train_status_label ? ` · ${s.train_status_label}` : ''}
              </option>
            )
          })}
        </select>
      </div>

      <div
        ref={listRef}
        className="mt-3 hidden max-h-[clamp(270px,60vh,720px)] overflow-auto lg:block"
      >
        {visibleIndices.length === 0 && (
          <p className="py-4 text-center text-xs text-[var(--sub)]">조건에 맞는 세션이 없습니다.</p>
        )}
        {visibleIndices.map((idx) => {
          const s = sessions[idx]
          const active = idx === activeSessionIndex
          const waitCnt = s.rows.filter((r) => decisions.get(r.id) === 'pending').length
          const progress = s.rows.length ? `${s.rows.length - waitCnt} / ${s.rows.length} 검토` : '검수할 구간 없음'
          return (
            <button
              key={s.session_id}
              type="button"
              aria-current={active ? 'true' : undefined}
              title={s.session_id}
              onClick={() => onSelectSession(idx)}
              className={`mb-1 block w-full rounded-lg border px-2.5 py-2 text-left text-[13px] transition-colors ${
                active
                  ? 'border-[#a8bff0] bg-[#e9f0ff] text-[#173b82]'
                  : 'border-transparent hover:bg-[var(--wash)]'
              }`}
            >
              <span className="mb-0.5 block text-xs text-[var(--sub)]">
                {s.day}
                {s.train_status_label && (
                  <span className={`ml-1.5 inline-block rounded-full px-1.5 py-px text-[11px] font-bold ${badgeClasses(statusBadgeTone(s.train_status_code))}`}>
                    {s.train_status_label}
                  </span>
                )}
              </span>
              <span className="block font-medium">{s.title || s.session_id}</span>
              <small className="mt-0.5 block text-xs text-[var(--sub)]">{progress}</small>
            </button>
          )
        })}
      </div>
    </aside>
  )
}
