export type Decision = 'accept' | 'reject' | 'pending'

export type SessionFilter =
  | 'all'
  | 'waiting'
  | 'untrained'
  | 'trained'
  | 'warn'
  | 'pred_mismatch'

export type ClipFilter =
  | 'all'
  | 'pending'
  | 'accept'
  | 'reject'
  | 'rest'
  | 'warn'
  | 'pred_mismatch'
  | 'relabeled'

export interface TrackingAnchor {
  t: number
  box_2d: number[]
  confidence: number
  nearest?: boolean
}

export interface RowView {
  id: string
  movement: string
  original_movement: string
  relabeled: boolean
  clip: string
  decision: Decision
  black_frames_10fps: number
  start_sec: number
  end_sec: number
  sample_kind: string
  clip_start_sec: number
  clip_end_sec: number
  core_offset_start: number
  core_offset_end: number
  confirmation_status: string
  tracking_boxes: number
  rest_source: string
  has_sensor: boolean
  anchors: TrackingAnchor[]
  qa_preview: string
  pred_movement: string
  pred_conf?: number
  pred_top2: string
  pred_top2_conf?: number
  pred_trained: boolean
}

export interface SessionView {
  session_id: string
  day: string
  title: string
  sort: number
  record_id?: number
  source: string
  status: string
  count: number
  note: string
  needs_sensor?: boolean
  rows: RowView[]
  train_status_code: string
  train_status_label: string
}

export interface SessionStatus {
  session_id: string
  train_status_code: string
  train_status_label: string
}

export interface CountsSummary {
  total: number
  accept: number
  reject: number
  pending: number
}

export interface PredMeta {
  mode: string
  backend?: string
  classes: string[]
}

export interface BaselineSummary {
  present: boolean
  samples: number
  sessions: number
  status: string
}

export interface TemporalSummary {
  present: boolean
  compatible: boolean
  classes: number
  samples: number
  evaluated: boolean
  eval_needs_refresh?: boolean
  accuracy?: number
  macro_f1?: number
}

export interface CounterSummary {
  present: boolean
  mode?: string
  classes: number
  bouts: number
  evaluated: boolean
  rep_mae?: number
  timing_f1?: number
}

export interface ModelSummary {
  baseline: BaselineSummary
  temporal: TemporalSummary
  counter: CounterSummary
}

export interface BootstrapResponse {
  profile: number
  sessions: SessionView[]
  movements: string[]
  pred_meta: PredMeta
  models: ModelSummary
  counts: CountsSummary
  cmd_prefix: string
}

export interface PatchDecisionsResponse {
  saved: number
  counts: CountsSummary
  session_statuses: SessionStatus[]
  baseline_status: string
}

export interface PatchRelabelsResponse {
  saved: number
  relabels: Record<string, string>
  session_statuses: SessionStatus[]
  baseline_status: string
}

export interface ImportDecisionsRequest {
  version: number
  decisions: Record<string, Decision>
  relabels?: Record<string, string>
  relabels_complete?: boolean
  replace?: boolean
}

export interface ImportDecisionsResponse {
  applied: number
  relabels_applied: number
  counts: CountsSummary
  session_statuses: SessionStatus[]
  baseline_status: string
}
