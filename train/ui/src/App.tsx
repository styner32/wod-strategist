import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { BulkAcceptDialog } from './components/BulkAcceptDialog.tsx'
import { ClipListPanel } from './components/ClipListPanel.tsx'
import { PredictionBar } from './components/PredictionBar.tsx'
import { RelabelBar } from './components/RelabelBar.tsx'
import { SessionSidebar } from './components/SessionSidebar.tsx'
import { VideoPlayer } from './components/VideoPlayer.tsx'
import {
  ApiError,
  EXPORT_URL,
  fetchBootstrap,
  importDecisions,
  patchDecisions,
  patchRelabels,
} from './lib/api.ts'
import {
  CONF_LABELS,
  DECISION_LABELS,
  REST_SOURCE_LABELS,
  buildBulkAcceptMutation,
  buildBulkUndoMutation,
  bulkAcceptTargets,
  canonicalMovement,
  clipDuration,
  clipMatchesFilter,
  effectiveMovement,
  fmtSec,
  formatPeriod,
  hasPadding,
  isRelabeled,
  isRest,
  nextAfterDecision,
  origMovement,
  resolveSelectionAfterBootstrap,
  rowNumberLabel,
  sessionMatchesFilter,
} from './lib/reviewLogic.ts'
import { createSaveQueue, type SaveQueueState } from './lib/saveQueue.ts'
import { runDiscardAndReload, runImportWithReload } from './lib/studioSync.ts'
import type {
  BootstrapResponse,
  ClipFilter,
  CountsSummary,
  Decision,
  ImportDecisionsRequest,
  RowView,
  SessionFilter,
  SessionStatus,
  SessionView,
} from './types.ts'

function formatTime(ts: number): string {
  const d = new Date(ts)
  const hh = String(d.getHours()).padStart(2, '0')
  const mm = String(d.getMinutes()).padStart(2, '0')
  const ss = String(d.getSeconds()).padStart(2, '0')
  return `${hh}:${mm}:${ss}`
}

function computeCounts(
  sessions: readonly SessionView[],
  decisions: ReadonlyMap<string, Decision>,
): CountsSummary {
  let total = 0
  let accept = 0
  let reject = 0
  for (const s of sessions) {
    for (const r of s.rows) {
      total++
      const d = decisions.get(r.id) ?? 'pending'
      if (d === 'accept') accept++
      else if (d === 'reject') reject++
    }
  }
  return { total, accept, reject, pending: total - accept - reject }
}

export default function App() {
  const [data, setData] = useState<BootstrapResponse | null>(null)
  const [sessions, setSessions] = useState<SessionView[]>([])
  const [decisions, setDecisions] = useState<Map<string, Decision>>(() => new Map())
  const [relabels, setRelabels] = useState<Map<string, string>>(() => new Map())
  const [brokenIds, setBrokenIds] = useState<Set<string>>(() => new Set())
  const [loading, setLoading] = useState(true)
  const [loadError, setLoadError] = useState<string | null>(null)

  const [sessionFilter, setSessionFilter] = useState<SessionFilter>('all')
  const [stateFilter, setStateFilter] = useState<ClipFilter>('all')
  const [movementFilter, setMovementFilter] = useState('all')
  const [activeSessionId, setActiveSessionId] = useState<string | null>(null)
  const [activeRowId, setActiveRowId] = useState<string | null>(null)
  const [speed, setSpeed] = useState(1)
  const [showOverlay, setShowOverlay] = useState(true)

  const [bulkOpen, setBulkOpen] = useState(false)
  const [bulkSnapshot, setBulkSnapshot] = useState<RowView[]>([])
  const [lastBulkUndo, setLastBulkUndo] = useState<Array<[string, Decision]> | null>(null)
  const [message, setMessage] = useState<{ text: string; warning: boolean }>({ text: '', warning: false })
  const [syncBusy, setSyncBusy] = useState(false)
  const [desyncedReason, setDesyncedReason] = useState<string | null>(null)
  const [saveState, setSaveState] = useState<SaveQueueState>({
    pendingCount: 0,
    lastSavedAt: null,
    error: null,
  })

  const videoRef = useRef<HTMLVideoElement | null>(null)
  const fileInputRef = useRef<HTMLInputElement>(null)
  const syncBusyRef = useRef(false)
  const desyncedRef = useRef(false)
  const activeSessionIdRef = useRef<string | null>(null)
  const activeRowIdRef = useRef<string | null>(null)
  const stateFilterRef = useRef<ClipFilter>('all')
  const movementFilterRef = useRef('all')
  activeSessionIdRef.current = activeSessionId
  activeRowIdRef.current = activeRowId
  stateFilterRef.current = stateFilter
  movementFilterRef.current = movementFilter
  const saveQueueRef = useRef<ReturnType<typeof createSaveQueue> | null>(null)
  if (saveQueueRef.current === null) {
    saveQueueRef.current = createSaveQueue((next) => setSaveState(next))
  }
  const editBlocked = syncBusy || desyncedReason !== null
  const syncActionBlocked = saveState.pendingCount > 0 || saveState.error !== null || syncBusy || desyncedReason !== null

  const predClasses = useMemo(
    () => new Set(data?.pred_meta.classes ?? []),
    [data?.pred_meta.classes],
  )

  const applyServerStatuses = useCallback((statuses: SessionStatus[], baselineStatus?: string) => {
    const byId = new Map(statuses.map((st) => [st.session_id, st]))
    setSessions((prev) =>
      prev.map((s) => {
        const st = byId.get(s.session_id)
        if (!st) return s
        return {
          ...s,
          train_status_code: st.train_status_code,
          train_status_label: st.train_status_label,
        }
      }),
    )
    if (baselineStatus) {
      setData((prev) =>
        prev
          ? {
              ...prev,
              models: {
                ...prev.models,
                baseline: { ...prev.models.baseline, status: baselineStatus },
              },
            }
          : prev,
      )
    }
  }, [])

  const applyBootstrap = useCallback((boot: BootstrapResponse, preserveSelection: boolean) => {
    const decMap = new Map<string, Decision>()
    const relMap = new Map<string, string>()
    for (const s of boot.sessions) {
      for (const r of s.rows) {
        decMap.set(r.id, r.decision)
        if (r.relabeled) {
          relMap.set(r.id, canonicalMovement(r.movement))
        }
      }
    }
    const sel = resolveSelectionAfterBootstrap(
      boot.sessions,
      activeSessionIdRef.current,
      activeRowIdRef.current,
      stateFilterRef.current,
      movementFilterRef.current,
      decMap,
      relMap,
      preserveSelection,
    )
    desyncedRef.current = false
    setDesyncedReason(null)
    setData(boot)
    setSessions(boot.sessions)
    setDecisions(decMap)
    setRelabels(relMap)
    setLastBulkUndo(null)
    setActiveSessionId(sel.sessionId)
    setActiveRowId(sel.rowId)
    setStateFilter(sel.stateFilter)
    setMovementFilter(sel.movementFilter)
  }, [])

  const loadData = useCallback(async (preserveSelection = false, skipGuard = false) => {
    if (!skipGuard && (saveQueueRef.current!.hasUnfinished() || syncBusyRef.current)) {
      setMessage({
        text: '미저장 변경 사항 또는 저장 오류가 남아 있습니다. 먼저 저장을 완료하거나 재시도하세요.',
        warning: true,
      })
      return
    }
    setLoading(true)
    setLoadError(null)
    syncBusyRef.current = true
    setSyncBusy(true)
    try {
      const run = async () => {
        const boot = await fetchBootstrap()
        applyBootstrap(boot, preserveSelection)
      }
      if (skipGuard) {
        await run()
      } else {
        await saveQueueRef.current!.runExclusive(run)
      }
    } catch (err) {
      setLoadError(err instanceof Error ? err.message : '데이터를 불러오지 못했습니다.')
    } finally {
      syncBusyRef.current = false
      setSyncBusy(false)
      setLoading(false)
    }
  }, [applyBootstrap])

  useEffect(() => {
    void loadData(false, true)
  }, [loadData])

  const counts = useMemo(() => computeCounts(sessions, decisions), [decisions, sessions])

  const visibleSessionIndices = useMemo(() => {
    const out: number[] = []
    sessions.forEach((s, idx) => {
      if (sessionMatchesFilter(s, sessionFilter, decisions, relabels, predClasses)) {
        out.push(idx)
      }
    })
    return out
  }, [decisions, predClasses, relabels, sessionFilter, sessions])

  const activeSessionIndex = useMemo(
    () => (activeSessionId ? sessions.findIndex((s) => s.session_id === activeSessionId) : -1),
    [activeSessionId, sessions],
  )

  const effectiveSessionIndex = visibleSessionIndices.includes(activeSessionIndex)
    ? activeSessionIndex
    : (visibleSessionIndices[0] ?? -1)

  const activeSession = effectiveSessionIndex >= 0 ? sessions[effectiveSessionIndex] : null

  const activeSessionRowIds = useMemo(
    () => new Set(activeSession?.rows.map((r) => r.id) ?? []),
    [activeSession],
  )

  const movementsInSession = useMemo(() => {
    if (!activeSession) return []
    const set = new Set<string>()
    for (const r of activeSession.rows) {
      set.add(effectiveMovement(r, relabels))
    }
    return Array.from(set).sort()
  }, [activeSession, relabels])

  const effectiveMovementFilter =
    movementFilter === 'all' || movementsInSession.includes(movementFilter) ? movementFilter : 'all'

  const filtered = useMemo(() => {
    if (!activeSession) return []
    return activeSession.rows.filter((r) =>
      clipMatchesFilter(r, stateFilter, effectiveMovementFilter, decisions, relabels, predClasses),
    )
  }, [activeSession, decisions, effectiveMovementFilter, predClasses, relabels, stateFilter])

  const currentRow = useMemo(() => {
    if (!filtered.length) return null
    const exact = filtered.find((r) => r.id === activeRowId)
    if (exact) return exact
    return filtered.find((r) => decisions.get(r.id) === 'pending') ?? filtered[0]
  }, [activeRowId, decisions, filtered])

  const currentIdxInFiltered = currentRow ? filtered.findIndex((r) => r.id === currentRow.id) : -1
  const currentIdxInSession =
    currentRow && activeSession ? activeSession.rows.findIndex((r) => r.id === currentRow.id) : -1
  const isCurrentBroken = Boolean(currentRow && brokenIds.has(currentRow.id))
  const visPos = visibleSessionIndices.indexOf(effectiveSessionIndex)

  const bulkPendingCount = useMemo(
    () =>
      bulkAcceptTargets(
        filtered,
        activeSessionRowIds,
        decisions,
        relabels,
        predClasses,
        brokenIds,
        false,
      ).length,
    [activeSessionRowIds, brokenIds, decisions, filtered, predClasses, relabels],
  )

  const selectSession = useCallback(
    (index: number) => {
      const s = sessions[index]
      setActiveSessionId(s?.session_id ?? null)
      setStateFilter('all')
      setMovementFilter('all')
      const nextRow = s?.rows.find((r) => decisions.get(r.id) === 'pending') ?? s?.rows[0] ?? null
      setActiveRowId(nextRow?.id ?? null)
      setMessage({ text: '', warning: false })
    },
    [decisions, sessions],
  )

  const handleMark = useCallback(
    (value: Decision) => {
      if (syncBusyRef.current || desyncedRef.current) return
      if (!currentRow || !activeSession) return
      if (isCurrentBroken && value === 'accept') return

      const rowId = currentRow.id
      const label = `${rowNumberLabel(currentIdxInSession >= 0 ? currentIdxInSession : 0)}번 ${value === 'pending' ? '보류' : DECISION_LABELS[value]}`
      setLastBulkUndo(null)

      const nextDecisions = new Map(decisions)
      nextDecisions.set(rowId, value)
      setDecisions(nextDecisions)

      const { nextRowId, nextSessionIndex } = nextAfterDecision(
        filtered,
        rowId,
        stateFilter,
        sessions,
        visibleSessionIndices,
        effectiveSessionIndex,
        nextDecisions,
      )
      if (nextSessionIndex !== null) {
        const ns = sessions[nextSessionIndex]
        setActiveSessionId(ns?.session_id ?? null)
        setStateFilter('all')
        setMovementFilter('all')
        const nr = ns?.rows.find((r) => nextDecisions.get(r.id) === 'pending') ?? ns?.rows[0] ?? null
        setActiveRowId(nr?.id ?? null)
        setMessage({ text: `${label} · 다음 운동으로 이동했습니다.`, warning: false })
      } else if (nextRowId && nextRowId !== rowId) {
        setActiveRowId(nextRowId)
        setMessage({ text: label, warning: false })
      } else {
        setActiveRowId(rowId)
        setMessage({ text: `${label} · 현재 목록의 끝입니다.`, warning: false })
      }

      void saveQueueRef.current!.enqueue(async () => {
        const resp = await patchDecisions({ [rowId]: value })
        applyServerStatuses(resp.session_statuses, resp.baseline_status)
      })
    },
    [
      activeSession,
      applyServerStatuses,
      currentIdxInSession,
      currentRow,
      decisions,
      effectiveSessionIndex,
      filtered,
      isCurrentBroken,
      sessions,
      stateFilter,
    ],
  )

  const handleApplyRelabel = useCallback(
    (nextMov: string) => {
      if (syncBusyRef.current || desyncedRef.current) return
      if (!currentRow) return
      const cleaned = canonicalMovement(nextMov)
      if (!cleaned) {
        setMessage({ text: '교정할 동작명을 입력하세요.', warning: true })
        return
      }
      const orig = canonicalMovement(origMovement(currentRow))
      const rowId = currentRow.id
      setLastBulkUndo(null)
      setRelabels((prev) => {
        const next = new Map(prev)
        if (cleaned === orig) next.delete(rowId)
        else next.set(rowId, cleaned)
        return next
      })
      setMessage({
        text: cleaned === orig ? '원본 동작으로 되돌렸습니다.' : `동작을 ${cleaned}(으)로 교정했습니다.`,
        warning: false,
      })
      void saveQueueRef.current!.enqueue(async () => {
        const resp = await patchRelabels({ [rowId]: cleaned === orig ? '' : cleaned })
        applyServerStatuses(resp.session_statuses, resp.baseline_status)
      })
    },
    [applyServerStatuses, currentRow],
  )

  const handleResetRelabel = useCallback(() => {
    if (syncBusyRef.current || desyncedRef.current) return
    if (!currentRow) return
    const rowId = currentRow.id
    setLastBulkUndo(null)
    setRelabels((prev) => {
      const next = new Map(prev)
      next.delete(rowId)
      return next
    })
    setMessage({ text: '원본 동작으로 되돌렸습니다.', warning: false })
    void saveQueueRef.current!.enqueue(async () => {
      const resp = await patchRelabels({ [rowId]: '' })
      applyServerStatuses(resp.session_statuses, resp.baseline_status)
    })
  }, [applyServerStatuses, currentRow])

  const handleOpenBulkDialog = useCallback(() => {
    if (syncBusyRef.current || desyncedRef.current) return
    const waiting = filtered.filter((r) => activeSessionRowIds.has(r.id) && decisions.get(r.id) === 'pending')
    if (waiting.length === 0) return
    setBulkSnapshot(waiting)
    setBulkOpen(true)
  }, [activeSessionRowIds, decisions, filtered])

  const handleConfirmBulk = useCallback(
    (targets: RowView[]) => {
      if (syncBusyRef.current || desyncedRef.current) return
      if (targets.length === 0) {
        setMessage({ text: '일괄 채택할 대상이 없습니다.', warning: true })
        return
      }
      const { payload, undoEntries } = buildBulkAcceptMutation(targets, decisions)
      const count = Object.keys(payload).length
      if (count === 0) {
        setMessage({ text: '일괄 채택할 대상이 없습니다.', warning: true })
        return
      }
      setDecisions((prev) => {
        const next = new Map(prev)
        for (const [id, dec] of Object.entries(payload)) {
          next.set(id, dec)
        }
        return next
      })
      setLastBulkUndo(undoEntries)
      setMessage({
        text: `${count}개 대기 구간을 일괄 채택해 자동 저장합니다.`,
        warning: false,
      })
      void saveQueueRef.current!.enqueue(async () => {
        const resp = await patchDecisions(payload)
        applyServerStatuses(resp.session_statuses, resp.baseline_status)
      })
    },
    [applyServerStatuses, decisions],
  )

  const handleUndoBulk = useCallback(() => {
    if (syncBusyRef.current || desyncedRef.current || saveQueueRef.current!.getState().error !== null) return
    if (!lastBulkUndo) return
    const undoEntries = lastBulkUndo
    const payload = buildBulkUndoMutation(undoEntries)
    if (Object.keys(payload).length === 0) return
    setDecisions((prev) => {
      const next = new Map(prev)
      for (const [id, prevDec] of Object.entries(payload)) {
        next.set(id, prevDec)
      }
      return next
    })
    setLastBulkUndo(null)
    setMessage({ text: `${undoEntries.length}개 구간의 일괄 채택을 되돌렸습니다.`, warning: false })
    void saveQueueRef.current!.enqueue(async () => {
      const resp = await patchDecisions(payload)
      applyServerStatuses(resp.session_statuses, resp.baseline_status)
    })
  }, [applyServerStatuses, lastBulkUndo])

  const handleExport = useCallback(() => {
    if (saveQueueRef.current!.hasUnfinished() || syncBusyRef.current || desyncedRef.current) {
      setMessage({
        text: desyncedRef.current
          ? '최신 상태를 다시 불러온 뒤 백업할 수 있습니다.'
          : '저장이 완료된 뒤 백업할 수 있습니다. 미저장 변경 사항을 먼저 저장하세요.',
        warning: true,
      })
      return
    }
    const link = document.createElement('a')
    link.href = EXPORT_URL
    link.download = 'motion-decisions.json'
    document.body.appendChild(link)
    link.click()
    link.remove()
  }, [])

  const handleDiscardAndReload = useCallback(async () => {
    if (!window.confirm('저장되지 않은 변경 사항을 버리고 서버의 최신 판정으로 다시 불러올까요?')) {
      return
    }
    syncBusyRef.current = true
    setSyncBusy(true)
    try {
      await runDiscardAndReload({
        queue: saveQueueRef.current!,
        fetchBootstrapFn: fetchBootstrap,
        onBeforeDiscard: () => {
          setLastBulkUndo(null)
          setLoadError(null)
        },
        onBootstrapLoaded: (boot) => {
          applyBootstrap(boot, true)
          setMessage({ text: '서버의 최신 판정으로 다시 불러왔습니다.', warning: false })
        },
        onDesynced: (reason) => {
          desyncedRef.current = true
          setDesyncedReason(reason)
          setMessage({ text: reason, warning: true })
        },
      })
    } finally {
      syncBusyRef.current = false
      setSyncBusy(false)
    }
  }, [applyBootstrap])

  const handleImportFile = useCallback(
    async (e: React.ChangeEvent<HTMLInputElement>) => {
      const file = e.target.files?.[0]
      e.target.value = ''
      if (!file) return
      if (saveQueueRef.current!.hasUnfinished() || syncBusyRef.current || desyncedRef.current) {
        setMessage({
          text: desyncedRef.current
            ? '최신 상태를 다시 불러온 뒤 가져올 수 있습니다.'
            : '미저장 변경 사항 또는 저장 오류가 남아 있습니다. 먼저 저장을 완료하거나 재시도하세요.',
          warning: true,
        })
        return
      }
      syncBusyRef.current = true
      setSyncBusy(true)
      try {
        const parsed = JSON.parse(await file.text()) as ImportDecisionsRequest
        if (parsed.version !== 2 || !parsed.decisions || typeof parsed.decisions !== 'object' || Array.isArray(parsed.decisions)) {
          throw new Error('현재 검수 화면에서 내보낸 v2 motion-decisions.json이 필요합니다.')
        }
        await runImportWithReload({
          parsed,
          queue: saveQueueRef.current!,
          importFn: importDecisions,
          confirmReplace: (count) =>
            window.confirm(`기존 판정 또는 교정 ${count}건과 충돌합니다. 파일의 값으로 덮어쓸까요?`),
          isConflictError: (err) => ({
            isConflict: err instanceof ApiError && err.status === 409,
            conflicts: err instanceof ApiError ? (err.conflicts ?? 0) : 0,
          }),
          isExplicitRejection: (err) => err instanceof ApiError && err.status >= 400 && err.status < 500,
          fetchBootstrapFn: fetchBootstrap,
          onImportCommitted: () => {
            setLastBulkUndo(null)
            setLoadError(null)
          },
          onImportUncertain: () => {
            setLastBulkUndo(null)
            setLoadError(null)
          },
          onBootstrapLoaded: (boot, resp, replaced) => {
            applyBootstrap(boot, false)
            setMessage({
              text:
                `판정 ${resp.applied}개 ${replaced ? '덮어쓰기' : '가져오기'} 완료` +
                (resp.relabels_applied ? ` · 교정 ${resp.relabels_applied}건` : ''),
              warning: false,
            })
          },
          onDesynced: (reason) => {
            desyncedRef.current = true
            setDesyncedReason(reason)
            setMessage({ text: reason, warning: true })
          },
        })
      } catch (err) {
        setMessage({
          text: err instanceof Error ? err.message : '판정 파일 형식을 확인하세요.',
          warning: true,
        })
      } finally {
        syncBusyRef.current = false
        setSyncBusy(false)
      }
    },
    [applyBootstrap],
  )

  const handlePrev = useCallback(() => {
    if (currentIdxInFiltered > 0) {
      setActiveRowId(filtered[currentIdxInFiltered - 1].id)
      setMessage({ text: '', warning: false })
    }
  }, [currentIdxInFiltered, filtered])

  const handleNext = useCallback(() => {
    if (currentIdxInFiltered >= 0 && currentIdxInFiltered < filtered.length - 1) {
      setActiveRowId(filtered[currentIdxInFiltered + 1].id)
      setMessage({ text: '', warning: false })
    }
  }, [currentIdxInFiltered, filtered])

  const handleAdvanceSession = useCallback(() => {
    if (visPos >= 0 && visPos + 1 < visibleSessionIndices.length) {
      selectSession(visibleSessionIndices[visPos + 1])
    }
  }, [selectSession, visPos, visibleSessionIndices])

  // Global keyboard shortcuts matching review.html.
  useEffect(() => {
    function onKeyDown(e: KeyboardEvent) {
      if (bulkOpen) return
      if (e.metaKey || e.altKey || e.ctrlKey || e.repeat || e.isComposing) return
      const target = e.target as HTMLElement | null
      if (target && ['INPUT', 'SELECT', 'TEXTAREA'].includes(target.tagName)) return
      const key = e.key.toLowerCase()
      if (key === 'a') {
        e.preventDefault()
        handleMark('accept')
      } else if (key === 'x') {
        e.preventDefault()
        handleMark('reject')
      } else if (key === 'p') {
        e.preventDefault()
        handleMark('pending')
      } else if (key === 'b') {
        e.preventDefault()
        if (currentRow && !isCurrentBroken) setShowOverlay((v) => !v)
      } else if (key === 'c') {
        e.preventDefault()
        document.getElementById('btn-core')?.click()
      } else if (key === ' ') {
        e.preventDefault()
        const video = videoRef.current
        if (!video || !currentRow || isCurrentBroken) return
        if (video.paused) video.play().catch(() => {})
        else video.pause()
      } else if (key === 'arrowleft') {
        e.preventDefault()
        handlePrev()
      } else if (key === 'arrowright') {
        e.preventDefault()
        handleNext()
      }
    }
    window.addEventListener('keydown', onKeyDown)
    return () => window.removeEventListener('keydown', onKeyDown)
  }, [bulkOpen, currentRow, handleMark, handleNext, handlePrev, isCurrentBroken])

  const cmdPrefix = data?.cmd_prefix ?? 'train/.venv/bin/python train/run.py'
  const currentDecision = currentRow ? (decisions.get(currentRow.id) ?? 'pending') : null
  const currentEffMov = currentRow ? effectiveMovement(currentRow, relabels) : ''
  const currentIsRest = isRest(currentRow, relabels)
  const currentConfLabel = currentRow?.confirmation_status ? CONF_LABELS[currentRow.confirmation_status] : undefined
  const currentConfWarn =
    currentRow?.confirmation_status === 'rest_override' ||
    currentRow?.confirmation_status === 'confirmed_movement_mismatch' ||
    currentRow?.confirmation_status === 'confirmed_incomplete'

  const emptyMessage = !activeSession
    ? '로컬에 준비된 운동 기록이 없습니다.'
    : activeSession.rows.length > 0
      ? '선택한 조건에 맞는 구간이 없습니다.'
      : activeSession.note || '이 운동에는 검수할 구간이 없습니다.'

  return (
    <div className="min-h-screen">
      <header className="bg-[var(--ink)] text-white">
        <div className="mx-auto flex max-w-[1320px] flex-wrap items-center justify-between gap-2 px-5 py-3">
          <span className="text-[19px] font-extrabold tracking-tight">FormBuddy</span>
          <span className="text-xs text-[#d7faad]">● 로컬 자동저장 스튜디오 · 루프백 전용</span>
        </div>
      </header>

      <main className="mx-auto max-w-[1320px] px-5">
        <div className="flex flex-wrap items-center justify-between gap-3 py-4">
          <div>
            <h1 className="text-[25px] font-bold tracking-tight">운동 기록 검수</h1>
            <p className="mt-0.5 text-[13px] text-[var(--sub)]">
              판정과 종목 교정은 로컬 <code>decisions.json</code> · <code>relabels.json</code>에 즉시 자동 저장됩니다.
            </p>
          </div>
          <div className="flex flex-wrap items-center gap-2">
            <span
              role="status"
              aria-live="polite"
              className={`rounded-full px-2.5 py-1 text-xs font-semibold ${
                saveState.error
                  ? 'bg-[#fdeae6] text-[var(--no)]'
                  : saveState.pendingCount > 0
                    ? 'bg-[#fff0db] text-[var(--amber)]'
                    : 'bg-[#e1f3ec] text-[var(--ok)]'
              }`}
            >
              {saveState.error
                ? '저장 오류'
                : saveState.pendingCount > 0
                  ? `저장 중 (${saveState.pendingCount})…`
                  : saveState.lastSavedAt
                    ? `자동 저장됨 ${formatTime(saveState.lastSavedAt)}`
                    : '자동 저장 준비됨'}
            </span>
            <button
              type="button"
              disabled={syncActionBlocked}
              title={syncActionBlocked ? '저장이 완료된 뒤 새로고침할 수 있습니다.' : undefined}
              onClick={() => void loadData(true)}
              className="cursor-pointer rounded-lg border border-[var(--line)] bg-white px-3 py-2 text-xs font-semibold hover:bg-[var(--wash)] disabled:cursor-not-allowed disabled:opacity-50"
            >
              새로고침
            </button>
            <input
              ref={fileInputRef}
              type="file"
              accept=".json,application/json"
              hidden
              onChange={(e) => void handleImportFile(e)}
            />
            <button
              type="button"
              disabled={syncActionBlocked}
              title={syncActionBlocked ? '저장이 완료된 뒤 가져올 수 있습니다.' : undefined}
              onClick={() => fileInputRef.current?.click()}
              className="cursor-pointer rounded-lg border border-[var(--line)] bg-white px-3 py-2 text-xs font-semibold hover:bg-[var(--wash)] disabled:cursor-not-allowed disabled:opacity-50"
            >
              판정 JSON 가져오기
            </button>
            <button
              type="button"
              disabled={syncActionBlocked}
              title={syncActionBlocked ? '저장이 완료된 뒤 백업할 수 있습니다.' : undefined}
              onClick={handleExport}
              className="cursor-pointer rounded-lg border border-[var(--blue)] bg-[var(--blue)] px-3 py-2 text-xs font-semibold text-white hover:brightness-95 disabled:cursor-not-allowed disabled:opacity-50"
            >
              JSON 백업
            </button>
          </div>
        </div>

        {saveState.error && (
          <div
            role="alert"
            className="mb-3 flex flex-wrap items-center justify-between gap-2 rounded-xl border border-[#ebbdb2] bg-[#fff4f1] px-4 py-2.5 text-sm text-[var(--no)]"
          >
            <span>자동 저장 실패: {saveState.error}</span>
            <div className="flex items-center gap-2">
              <button
                type="button"
                onClick={() => void saveQueueRef.current?.retry()}
                className="cursor-pointer rounded-lg border border-[var(--no)] bg-white px-3 py-1 text-xs font-semibold text-[var(--no)] hover:bg-[#fdeae6]"
              >
                재시도
              </button>
              <button
                type="button"
                onClick={() => void handleDiscardAndReload()}
                className="cursor-pointer rounded-lg border border-[var(--line)] bg-white px-3 py-1 text-xs font-semibold text-[var(--ink)] hover:bg-[var(--wash)]"
              >
                변경 버리고 새로고침
              </button>
            </div>
          </div>
        )}

        {desyncedReason && (
          <div
            role="alert"
            className="mb-3 flex flex-wrap items-center justify-between gap-2 rounded-xl border border-[#ebbdb2] bg-[#fff4f1] px-4 py-2.5 text-sm text-[var(--no)]"
          >
            <span>{desyncedReason}</span>
            <button
              type="button"
              disabled={syncBusy}
              onClick={() => void loadData(true, true)}
              className="cursor-pointer rounded-lg border border-[var(--no)] bg-white px-3 py-1 text-xs font-semibold text-[var(--no)] hover:bg-[#fdeae6] disabled:cursor-not-allowed disabled:opacity-50"
            >
              최신 상태 다시 불러오기
            </button>
          </div>
        )}

        {loadError && (
          <div
            role="alert"
            className="mb-3 rounded-xl border border-[#ebbdb2] bg-[#fff4f1] px-4 py-3 text-sm text-[var(--no)]"
          >
            {loadError}
          </div>
        )}

        {loading && !data ? (
          <div className="rounded-2xl border border-[var(--line)] bg-white p-10 text-center text-sm text-[var(--sub)]">
            로컬 데이터를 불러오는 중…
          </div>
        ) : data ? (
          <div className="grid grid-cols-1 items-start gap-3.5 lg:grid-cols-[minmax(220px,1fr)_minmax(380px,2fr)_minmax(260px,1.2fr)]">
            <SessionSidebar
              sessions={sessions}
              visibleIndices={visibleSessionIndices}
              activeSessionIndex={effectiveSessionIndex}
              sessionFilter={sessionFilter}
              counts={counts}
              models={data.models}
              decisions={decisions}
              onFilterChange={(next) => {
                setSessionFilter(next)
                setStateFilter('all')
                setMovementFilter('all')
              }}
              onSelectSession={selectSession}
            />

            <section className="min-w-0 rounded-2xl border border-[var(--line)] bg-white p-4">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <div className="flex items-center gap-2">
                  <span
                    title={currentRow?.id}
                    className="rounded bg-[#e6edf9] px-1.5 py-0.5 font-mono text-[13px] font-semibold text-[#23488a]"
                  >
                    {currentRow ? rowNumberLabel(currentIdxInSession >= 0 ? currentIdxInSession : 0) : '–'}
                  </span>
                  <h2 className="text-xl font-bold tracking-tight">
                    {currentRow
                      ? currentIsRest
                        ? `Rest · ${REST_SOURCE_LABELS[currentRow.rest_source] ?? '휴식'}`
                        : currentEffMov
                      : '검수할 구간 없음'}
                    {currentRow && isRelabeled(currentRow, relabels) && (
                      <span className="ml-1.5 inline-block rounded-full bg-[#fff0db] px-2 py-0.5 align-middle text-[11px] font-bold text-[var(--amber)]">
                        교정됨
                      </span>
                    )}
                  </h2>
                </div>
                {currentDecision && (
                  <strong
                    className={
                      currentDecision === 'accept'
                        ? 'text-[var(--ok)]'
                        : currentDecision === 'reject'
                          ? 'text-[var(--no)]'
                          : 'text-[var(--ink)]'
                    }
                  >
                    {DECISION_LABELS[currentDecision]}
                  </strong>
                )}
              </div>

              {currentRow && activeSession && (
                <p className="mt-1 text-[13px] text-[var(--sub)]">
                  {[
                    activeSession.day,
                    `원본 ${formatPeriod(currentRow)} (${fmtSec(currentRow.end_sec - currentRow.start_sec)}초)`,
                    hasPadding(currentRow) ? `클립 ${fmtSec(clipDuration(currentRow))}초` : '',
                    currentRow.has_sensor ? '가속도 포함' : '영상만',
                    Number(currentRow.tracking_boxes) > 0 ? `추적박스 ${Number(currentRow.tracking_boxes)}개` : '',
                    Number(currentRow.black_frames_10fps) > 0 ? '검은 화면 포함' : '',
                  ]
                    .filter(Boolean)
                    .join(' · ')}
                  {currentConfLabel && (
                    <>
                      {' · '}
                      <span className={currentConfWarn ? 'font-bold text-[var(--no)]' : 'text-[var(--ok)]'}>
                        {currentConfLabel}
                      </span>
                    </>
                  )}
                </p>
              )}

              <VideoPlayer
                row={currentRow}
                emptyMessage={emptyMessage}
                speed={speed}
                showOverlay={showOverlay}
                isBroken={isCurrentBroken}
                canPrev={currentIdxInFiltered > 0}
                canNext={currentIdxInFiltered >= 0 && currentIdxInFiltered < filtered.length - 1}
                canAdvanceSession={visPos >= 0 && visPos + 1 < visibleSessionIndices.length}
                onSpeedChange={setSpeed}
                onToggleOverlay={() => setShowOverlay((v) => !v)}
                onPrev={handlePrev}
                onNext={handleNext}
                onAdvanceSession={handleAdvanceSession}
                onMediaError={(id) =>
                  setBrokenIds((prev) => {
                    if (prev.has(id)) return prev
                    const next = new Set(prev)
                    next.add(id)
                    return next
                  })
                }
                onMediaLoaded={(id) =>
                  setBrokenIds((prev) => {
                    if (!prev.has(id)) return prev
                    const next = new Set(prev)
                    next.delete(id)
                    return next
                  })
                }
                videoRef={videoRef}
              />

              <div className="my-2.5 rounded-lg bg-[var(--wash)] px-3 py-2.5">
                <b className="block">
                  {currentIsRest
                    ? '본인이 이 구간 동안 운동하지 않고 휴식·이동·준비 상태였나요?'
                    : '본인이 표시된 동작을 한 번 온전히 수행했나요?'}
                </b>
                <small className="mt-0.5 block text-[13px] text-[var(--sub)]">
                  {currentIsRest
                    ? '실제 운동 반복이 포함되었거나 다른 사람만 보이면 제외하세요. 확인이 어려우면 보류하세요.'
                    : '다른 사람이나 동작, 잘린 구간, 두 번 이상 반복한 구간은 제외하세요. 가려져서 확인하기 어렵다면 보류하세요.'}
                </small>
              </div>

              <PredictionBar
                row={currentRow}
                predMeta={data.pred_meta}
                relabels={relabels}
                predClasses={predClasses}
                disabled={editBlocked}
                onApplyPrediction={handleApplyRelabel}
              />

              <RelabelBar
                row={currentRow}
                knownMovements={data.movements}
                relabels={relabels}
                disabled={editBlocked}
                onApplyRelabel={handleApplyRelabel}
                onResetRelabel={handleResetRelabel}
              />

              <div className="flex flex-wrap gap-1.5">
                <button
                  type="button"
                  disabled={!currentRow || isCurrentBroken || editBlocked}
                  onClick={() => handleMark('accept')}
                  className="min-w-[86px] flex-1 cursor-pointer rounded-lg border border-[var(--ok)] bg-[var(--ok)] px-1 py-3 font-semibold text-white hover:brightness-95 disabled:cursor-default disabled:opacity-50"
                >
                  <kbd className="mr-1 rounded border border-white/50 px-1 font-mono text-[11px]">A</kbd>
                  채택
                </button>
                <button
                  type="button"
                  disabled={!currentRow || editBlocked}
                  onClick={() => handleMark('reject')}
                  className="min-w-[86px] flex-1 cursor-pointer rounded-lg border border-[#e7cabe] bg-[#fff0ea] px-1 py-3 font-semibold text-[var(--no)] hover:brightness-95 disabled:cursor-default disabled:opacity-50"
                >
                  <kbd className="mr-1 rounded border border-[#a13722]/40 px-1 font-mono text-[11px]">X</kbd>
                  제외
                </button>
                <button
                  type="button"
                  disabled={!currentRow || editBlocked}
                  onClick={() => handleMark('pending')}
                  className="min-w-[86px] flex-1 cursor-pointer rounded-lg border border-[var(--line)] bg-white px-1 py-3 font-semibold hover:bg-[var(--wash)] disabled:cursor-default disabled:opacity-50"
                >
                  <kbd className="mr-1 rounded border border-slate-400/50 px-1 font-mono text-[11px]">P</kbd>
                  보류
                </button>
              </div>

              <p
                role="status"
                aria-live="polite"
                className={`my-2 min-h-[21px] text-[13px] ${message.warning ? 'text-[var(--no)]' : 'text-[var(--blue)]'}`}
              >
                {message.text}
              </p>
              <small className="text-xs text-[var(--sub)]">
                스페이스로 재생/정지 · B 추적박스 · C 핵심 시작 · 방향키 이동 · A/X/P 판정 후 자동 저장 및 다음 대기 구간 이동
              </small>
            </section>

            <ClipListPanel
              session={activeSession}
              filtered={filtered}
              activeRowId={currentRow?.id ?? null}
              stateFilter={stateFilter}
              movementFilter={effectiveMovementFilter}
              movementsInSession={movementsInSession}
              decisions={decisions}
              relabels={relabels}
              predClasses={predClasses}
              brokenIds={brokenIds}
              bulkPendingCount={bulkPendingCount}
              hasBulkUndo={Boolean(lastBulkUndo)}
              editBlocked={editBlocked}
              onStateFilterChange={setStateFilter}
              onMovementFilterChange={setMovementFilter}
              onSelectRow={(id) => {
                setActiveRowId(id)
                setMessage({ text: '', warning: false })
              }}
              onOpenBulkDialog={handleOpenBulkDialog}
              onUndoBulk={handleUndoBulk}
            />
          </div>
        ) : null}

        <footer className="py-5 text-[13px] text-[var(--sub)]">
          <b>재학습 · 상태 확인 명령</b> (스튜디오가 <code>.lock</code>을 공유하므로 동시 실행 충돌 없이 안전합니다)
          <code className="mt-1.5 block select-all font-mono text-[13px] text-[var(--ink)]">
            1) 기본+시계열 재학습: {cmdPrefix} train && {cmdPrefix} train-temporal
          </code>
          <code className="mt-1 block select-all font-mono text-[13px] text-[var(--ink)]">
            2) 누적 상태 확인: {cmdPrefix} status
          </code>
          <code className="mt-1 block select-all font-mono text-[13px] text-[var(--ink)]">
            3) 연속 카운터 재학습: {cmdPrefix} train-counter
          </code>
        </footer>
      </main>

      <BulkAcceptDialog
        open={bulkOpen}
        snapshot={bulkSnapshot}
        activeSessionRowIds={activeSessionRowIds}
        decisions={decisions}
        relabels={relabels}
        predClasses={predClasses}
        brokenIds={brokenIds}
        onConfirm={handleConfirmBulk}
        onClose={() => setBulkOpen(false)}
      />
    </div>
  )
}
