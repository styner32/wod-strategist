import { useEffect, useId, useMemo, useState } from 'react'
import { effectiveMovement, isRelabeled, origMovement } from '../lib/reviewLogic.ts'
import type { RowView } from '../types.ts'

interface RelabelBarProps {
  row: RowView | null
  knownMovements: readonly string[]
  relabels: ReadonlyMap<string, string>
  disabled?: boolean
  onApplyRelabel: (movement: string) => void
  onResetRelabel: () => void
}

const CUSTOM_SENTINEL = '__custom__'

export function RelabelBar({
  row,
  knownMovements,
  relabels,
  disabled = false,
  onApplyRelabel,
  onResetRelabel,
}: RelabelBarProps) {
  const selectId = useId()
  const customId = useId()
  const [selected, setSelected] = useState('')
  const [customValue, setCustomValue] = useState('')

  const orig = row ? origMovement(row) : ''
  const eff = row ? effectiveMovement(row, relabels) : ''
  const relabeled = isRelabeled(row, relabels)

  const options = useMemo(() => {
    if (!row) return []
    const set = new Set<string>([orig, eff, 'Rest', ...knownMovements, ...relabels.values()])
    return Array.from(set).filter(Boolean).sort()
  }, [eff, knownMovements, orig, relabels, row])

  useEffect(() => {
    if (!row) {
      setSelected('')
      setCustomValue('')
      return
    }
    setSelected(options.includes(eff) ? eff : orig)
    setCustomValue('')
  }, [eff, orig, row?.id]) // eslint-disable-line react-hooks/exhaustive-deps

  function handleSubmit(e: React.FormEvent) {
    e.preventDefault()
    if (!row) return
    const nextMov = selected === CUSTOM_SENTINEL ? customValue : selected
    onApplyRelabel(nextMov)
  }

  return (
    <form
      onSubmit={handleSubmit}
      className="my-2.5 flex flex-wrap items-center gap-1.5 rounded-lg border border-[var(--line)] bg-[#f8fafc] px-2.5 py-2"
    >
      <label htmlFor={selectId} className="text-xs font-bold text-[var(--sub)]">
        동작 교정
      </label>
      <select
        id={selectId}
        disabled={!row || disabled}
        value={selected}
        onChange={(e) => setSelected(e.target.value)}
        className="rounded-md border border-[var(--line)] bg-white px-2 py-1 text-[13px] text-[var(--ink)] disabled:opacity-50"
      >
        {options.map((m) => (
          <option key={m} value={m}>
            {m}
          </option>
        ))}
        <option value={CUSTOM_SENTINEL}>직접 입력...</option>
      </select>

      {selected === CUSTOM_SENTINEL && (
        <>
          <label htmlFor={customId} className="sr-only">동작명 직접 입력</label>
          <input
            id={customId}
            type="text"
            autoFocus
            disabled={disabled}
            value={customValue}
            onChange={(e) => setCustomValue(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === 'Enter') {
                e.preventDefault()
                // IME-safe Enter guard (including Safari WebKit compositionend order quirk).
                if (e.nativeEvent.isComposing || e.keyCode === 229) return
                e.currentTarget.form?.requestSubmit()
              }
            }}
            placeholder="동작명 직접 입력"
            className="w-40 rounded-md border border-[var(--line)] bg-white px-2 py-1 text-[13px] text-[var(--ink)]"
          />
        </>
      )}

      <button
        type="submit"
        disabled={!row || disabled}
        className="cursor-pointer rounded-md border border-[var(--line)] bg-white px-2.5 py-1 text-xs font-semibold hover:bg-[var(--wash)] disabled:cursor-default disabled:opacity-50"
      >
        교정
      </button>

      {relabeled && (
        <>
          <button
            type="button"
            disabled={disabled}
            onClick={onResetRelabel}
            className="cursor-pointer rounded-md border border-[var(--line)] bg-white px-2.5 py-1 text-xs font-semibold hover:bg-[var(--wash)] disabled:cursor-default disabled:opacity-50"
          >
            원래대로
          </button>
          <small className="text-xs text-[var(--sub)]">원본: {orig}</small>
        </>
      )}
    </form>
  )
}
