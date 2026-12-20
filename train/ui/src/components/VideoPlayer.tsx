import { useCallback, useEffect, useId, useRef, useState } from 'react'
import { mediaUrl } from '../lib/api.ts'
import {
  clipDuration,
  computeContainedRect,
  coreEnd,
  coreStart,
  hasPadding,
  selectActiveAnchor,
} from '../lib/reviewLogic.ts'
import type { RowView } from '../types.ts'

interface VideoPlayerProps {
  row: RowView | null
  emptyMessage: string
  speed: number
  showOverlay: boolean
  isBroken: boolean
  canPrev: boolean
  canNext: boolean
  canAdvanceSession: boolean
  onSpeedChange: (speed: number) => void
  onToggleOverlay: () => void
  onPrev: () => void
  onNext: () => void
  onAdvanceSession: () => void
  onMediaError: (rowId: string) => void
  onMediaLoaded: (rowId: string) => void
  videoRef: React.RefObject<HTMLVideoElement | null>
}

export function VideoPlayer({
  row,
  emptyMessage,
  speed,
  showOverlay,
  isBroken,
  canPrev,
  canNext,
  canAdvanceSession,
  onSpeedChange,
  onToggleOverlay,
  onPrev,
  onNext,
  onAdvanceSession,
  onMediaError,
  onMediaLoaded,
  videoRef,
}: VideoPlayerProps) {
  const speedId = useId()
  const canvasRef = useRef<HTMLCanvasElement>(null)
  const playheadRef = useRef<HTMLDivElement>(null)
  const [paused, setPaused] = useState(true)

  const padded = hasPadding(row)
  const clipDur = row ? Math.max(0.01, clipDuration(row)) : 1
  const coreLeftPct = row && padded ? Math.max(0, Math.min(100, (coreStart(row) / clipDur) * 100)) : 0
  const coreWidthPct =
    row && padded
      ? Math.max(0, Math.min(100 - coreLeftPct, ((coreEnd(row) - coreStart(row)) / clipDur) * 100))
      : 0

  const drawOverlay = useCallback(() => {
    const canvas = canvasRef.current
    const video = videoRef.current
    if (!canvas) return
    const cw = canvas.clientWidth
    const ch = canvas.clientHeight
    if (!cw || !ch) return
    const dpr = window.devicePixelRatio || 1
    if (canvas.width !== Math.round(cw * dpr) || canvas.height !== Math.round(ch * dpr)) {
      canvas.width = Math.round(cw * dpr)
      canvas.height = Math.round(ch * dpr)
    }
    const ctx = canvas.getContext('2d')
    if (!ctx) return
    ctx.setTransform(dpr, 0, 0, dpr, 0, 0)
    ctx.clearRect(0, 0, cw, ch)
    if (!showOverlay || !row || isBroken || !video || !row.anchors || row.anchors.length === 0) return
    const rect = computeContainedRect(cw, ch, video.videoWidth, video.videoHeight)
    if (!rect) return
    const active = selectActiveAnchor(row.anchors, Number(video.currentTime || 0))
    if (!active || !Array.isArray(active.box_2d) || active.box_2d.length !== 4) return
    const [ymin, xmin, ymax, xmax] = active.box_2d.map(Number)
    const x = rect.ox + (xmin / 1000) * rect.rw
    const y = rect.oy + (ymin / 1000) * rect.rh
    const w = ((xmax - xmin) / 1000) * rect.rw
    const h = ((ymax - ymin) / 1000) * rect.rh
    ctx.save()
    ctx.lineWidth = 2.5
    if (active.nearest) {
      ctx.strokeStyle = '#ffb300'
      ctx.setLineDash([6, 4])
    } else {
      ctx.strokeStyle = '#22e066'
      ctx.setLineDash([])
    }
    ctx.strokeRect(x, y, w, h)
    const label = active.nearest ? '근접 앵커' : 'TARGET'
    ctx.setLineDash([])
    ctx.font = 'bold 12px -apple-system, BlinkMacSystemFont, sans-serif'
    const tw = ctx.measureText(label).width + 10
    const ly = Math.max(0, y - 18)
    ctx.fillStyle = active.nearest ? '#ffb300' : '#22e066'
    ctx.fillRect(x, ly, tw, 18)
    ctx.fillStyle = '#0b0e14'
    ctx.fillText(label, x + 5, ly + 13)
    ctx.restore()
  }, [isBroken, row, showOverlay, videoRef])

  const updatePlayheadReadOnly = useCallback(() => {
    const video = videoRef.current
    const el = playheadRef.current
    if (!video || !el || !row || !padded) return
    const total = Math.max(
      0.01,
      Number.isFinite(video.duration) && video.duration > 0 ? video.duration : clipDuration(row),
    )
    const pct = Math.max(0, Math.min(100, (video.currentTime / total) * 100))
    el.style.left = `${pct.toFixed(2)}%`
  }, [padded, row, videoRef])

  useEffect(() => {
    drawOverlay()
    window.addEventListener('resize', drawOverlay)
    return () => window.removeEventListener('resize', drawOverlay)
  }, [drawOverlay])

  // Sync playback rate whenever speed changes or a new clip loads.
  useEffect(() => {
    const video = videoRef.current
    if (!video) return
    video.defaultPlaybackRate = speed
    video.playbackRate = speed
  }, [row?.id, speed, videoRef])

  // Reset playhead and trigger autoplay only when row ID changes.
  useEffect(() => {
    const video = videoRef.current
    if (playheadRef.current) {
      playheadRef.current.style.left = '0%'
    }
    if (!video) return
    if (!row) {
      video.pause()
      video.removeAttribute('src')
      video.load()
      setPaused(true)
      return
    }
    video.muted = true
    video.defaultPlaybackRate = speed
    video.playbackRate = speed
    video.play().catch(() => {
      setPaused(true)
    })
  }, [row?.id, videoRef]) // eslint-disable-line react-hooks/exhaustive-deps

  function togglePlay() {
    const video = videoRef.current
    if (!video || !row || isBroken) return
    if (video.paused) {
      video.play().catch(() => {})
    } else {
      video.pause()
    }
  }

  // Explicit user-intent seek only (never called from media event handlers).
  function jumpToCore() {
    const video = videoRef.current
    if (!video || !row || isBroken || !padded) return
    video.currentTime = coreStart(row)
    updatePlayheadReadOnly()
    drawOverlay()
  }

  function handleTimelineClick(e: React.MouseEvent<HTMLDivElement>) {
    const video = videoRef.current
    if (!video || !row || isBroken || !padded) return
    const rect = e.currentTarget.getBoundingClientRect()
    if (rect.width <= 0) return
    const ratio = Math.max(0, Math.min(1, (e.clientX - rect.left) / rect.width))
    const total =
      Number.isFinite(video.duration) && video.duration > 0 ? video.duration : clipDuration(row)
    video.currentTime = ratio * total
    updatePlayheadReadOnly()
    drawOverlay()
  }

  const videoSrc = row ? mediaUrl(row.clip) : undefined

  return (
    <div>
      <div className="relative my-2.5 grid place-items-center overflow-hidden rounded-xl bg-[#0d1c2b] text-white">
        <video
          ref={videoRef}
          src={videoSrc}
          autoPlay
          muted
          loop
          playsInline
          preload="auto"
          aria-label="현재 반복 구간, 클릭하면 재생 또는 일시정지"
          onClick={togglePlay}
          onPlay={() => setPaused(false)}
          onPause={() => setPaused(true)}
          onLoadedMetadata={() => {
            const video = videoRef.current
            if (video) video.playbackRate = speed
            drawOverlay()
          }}
          onLoadedData={() => {
            if (row) onMediaLoaded(row.id)
            drawOverlay()
          }}
          onTimeUpdate={() => {
            updatePlayheadReadOnly()
            drawOverlay()
          }}
          onSeeked={() => {
            updatePlayheadReadOnly()
            drawOverlay()
          }}
          onError={() => {
            if (row && videoRef.current?.error) onMediaError(row.id)
            drawOverlay()
          }}
          className="col-start-1 row-start-1 h-[clamp(230px,43vh,540px)] w-full min-w-0 cursor-pointer object-contain"
        />
        <canvas
          ref={canvasRef}
          aria-hidden="true"
          className="pointer-events-none z-10 col-start-1 row-start-1 h-full w-full"
        />
        {(!row || isBroken) && (
          <div className="z-20 col-start-1 row-start-1 max-w-[92%] rounded-lg bg-[#0d1c2be8] px-4 py-3 text-center text-sm">
            {isBroken
              ? '클립을 열 수 없습니다. 영상 파일 경로와 서버 상태를 확인하세요.'
              : emptyMessage}
          </div>
        )}
      </div>

      {padded && (
        <div
          aria-label="클립 내 핵심 구간 위치 (클릭해 이동)"
          onClick={handleTimelineClick}
          className="relative mb-2.5 h-3 cursor-pointer overflow-hidden rounded-md bg-[#dce4ee]"
        >
          <div
            style={{ left: `${coreLeftPct.toFixed(2)}%`, width: `${coreWidthPct.toFixed(2)}%` }}
            className="absolute inset-y-0 border-x-2 border-[var(--ok)] bg-[rgba(7,104,81,0.32)]"
          />
          <div
            ref={playheadRef}
            style={{ left: '0%' }}
            className="absolute inset-y-0 w-0.5 bg-[var(--ink)]"
          />
        </div>
      )}

      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex flex-wrap items-center gap-1.5">
          <button
            id="btn-play"
            type="button"
            disabled={!row || isBroken}
            onClick={togglePlay}
            className="cursor-pointer rounded-lg border border-[var(--line)] bg-white px-2.5 py-1.5 text-xs font-semibold hover:bg-[var(--wash)] disabled:cursor-default disabled:opacity-50"
          >
            {paused ? '▶ 재생' : 'Ⅱ 정지'}
          </button>
          {padded && (
            <button
              id="btn-core"
              type="button"
              disabled={!row || isBroken}
              onClick={jumpToCore}
              className="cursor-pointer rounded-lg border border-[var(--line)] bg-white px-2.5 py-1.5 text-xs font-semibold hover:bg-[var(--wash)] disabled:cursor-default disabled:opacity-50"
            >
              <kbd className="mr-1 rounded border border-slate-400/50 px-1 font-mono text-[10px]">C</kbd>
              핵심 시작
            </button>
          )}
          <button
            id="btn-toggle-box"
            type="button"
            disabled={!row || isBroken}
            onClick={onToggleOverlay}
            className="cursor-pointer rounded-lg border border-[var(--line)] bg-white px-2.5 py-1.5 text-xs font-semibold hover:bg-[var(--wash)] disabled:cursor-default disabled:opacity-50"
          >
            <kbd className="mr-1 rounded border border-slate-400/50 px-1 font-mono text-[10px]">B</kbd>
            {showOverlay ? '추적박스 켬' : '추적박스 끔'}
          </button>
          <label htmlFor={speedId} className="sr-only">재생 속도</label>
          <select
            id={speedId}
            disabled={!row}
            value={String(speed)}
            onChange={(e) => {
              onSpeedChange(Number(e.target.value))
              e.target.blur()
            }}
            className="rounded-lg border border-[var(--line)] bg-white px-2 py-1.5 text-xs disabled:opacity-50"
          >
            <option value="0.25">0.25배</option>
            <option value="0.5">0.5배</option>
            <option value="1">1배</option>
            <option value="1.5">1.5배</option>
            <option value="2">2배</option>
          </select>
        </div>

        <div className="flex flex-wrap items-center gap-1.5">
          {row?.qa_preview && (
            <a
              href={mediaUrl(row.qa_preview)}
              target="_blank"
              rel="noopener noreferrer"
              className="text-xs font-semibold text-[var(--blue)] hover:underline"
            >
              QA 프리뷰 열기
            </a>
          )}
          <button
            id="btn-prev"
            type="button"
            disabled={!canPrev}
            onClick={onPrev}
            className="cursor-pointer rounded-lg border border-[var(--line)] bg-white px-2.5 py-1.5 text-xs font-semibold hover:bg-[var(--wash)] disabled:cursor-default disabled:opacity-50"
          >
            ← 이전
          </button>
          <button
            id="btn-next"
            type="button"
            disabled={!canNext}
            onClick={onNext}
            className="cursor-pointer rounded-lg border border-[var(--line)] bg-white px-2.5 py-1.5 text-xs font-semibold hover:bg-[var(--wash)] disabled:cursor-default disabled:opacity-50"
          >
            다음 →
          </button>
          <button
            type="button"
            disabled={!canAdvanceSession}
            onClick={onAdvanceSession}
            className="cursor-pointer rounded-lg border border-[var(--line)] bg-white px-2.5 py-1.5 text-xs font-semibold hover:bg-[var(--wash)] disabled:cursor-default disabled:opacity-50"
          >
            다음 운동
          </button>
        </div>
      </div>
    </div>
  )
}
