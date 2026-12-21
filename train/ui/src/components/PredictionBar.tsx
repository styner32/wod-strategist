import {
  effectiveMovement,
  hasPred,
  isPredKnown,
  isPredLowConf,
  isPredMismatch,
} from '../lib/reviewLogic.ts'
import type { PredMeta, RowView } from '../types.ts'

interface PredictionBarProps {
  row: RowView | null
  predMeta: PredMeta
  relabels: ReadonlyMap<string, string>
  predClasses: ReadonlySet<string>
  disabled?: boolean
  onApplyPrediction: (movement: string) => void
}

export function PredictionBar({
  row,
  predMeta,
  relabels,
  predClasses,
  disabled = false,
  onApplyPrediction,
}: PredictionBarProps) {
  if (!row || !hasPred(row)) return null
  const mismatch = isPredMismatch(row, relabels, predClasses)
  const low = isPredLowConf(row)
  const known = isPredKnown(row, relabels, predClasses)
  const pct = Math.round(Number(row.pred_conf) * 100)
  const modeLabel = predMeta.mode === 'preview' ? 'TCN·예비' : 'TCN·검수'
  const trainTag = row.pred_trained ? '학습포함' : '미학습'
  let msg = `${modeLabel} (${trainTag}) · 예측: ${row.pred_movement} ${pct}%`
  if (!known) msg += ' · 모델 미등록 동작'
  if ((mismatch || low) && row.pred_top2 && Number.isFinite(Number(row.pred_top2_conf))) {
    msg += ` (2순위: ${row.pred_top2} ${Math.round(Number(row.pred_top2_conf) * 100)}%)`
  }

  const toneClass = mismatch
    ? 'border-[#ebbdb2] bg-[#fff4f1]'
    : low
      ? 'border-[#ecd19a] bg-[#fff9ec]'
      : 'border-[var(--line)] bg-[#f4f7fc]'

  const showApply = row.pred_movement !== effectiveMovement(row, relabels)

  return (
    <div className={`my-2.5 flex flex-wrap items-center justify-between gap-2 rounded-lg border px-2.5 py-2 text-xs ${toneClass}`}>
      <span>{msg}</span>
      {showApply && (
        <button
          type="button"
          disabled={disabled}
          onClick={() => onApplyPrediction(row.pred_movement)}
          className="cursor-pointer rounded-md border border-[var(--line)] bg-white px-2.5 py-1 text-xs font-semibold hover:bg-[var(--wash)] disabled:cursor-default disabled:opacity-50"
        >
          예측값으로 교정
        </button>
      )}
    </div>
  )
}
