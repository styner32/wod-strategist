import type {
  BootstrapResponse,
  Decision,
  ImportDecisionsRequest,
  ImportDecisionsResponse,
  PatchDecisionsResponse,
  PatchRelabelsResponse,
} from '../types.ts'

const STUDIO_HEADERS: Record<string, string> = {
  'Content-Type': 'application/json',
  'X-FormBuddy-Studio': '1',
}

export class ApiError extends Error {
  status: number
  conflicts?: number

  constructor(status: number, message: string, conflicts?: number) {
    super(message)
    this.name = 'ApiError'
    this.status = status
    this.conflicts = conflicts
  }
}

async function requestJSON<T>(url: string, init?: RequestInit): Promise<T> {
  const res = await fetch(url, init)
  if (!res.ok) {
    let message = `요청 실패 (${res.status})`
    let conflicts: number | undefined
    try {
      const data = (await res.json()) as { error?: string; conflicts?: number }
      if (data.error) message = data.error
      if (typeof data.conflicts === 'number') conflicts = data.conflicts
    } catch {
      // Keep fallback message.
    }
    throw new ApiError(res.status, message, conflicts)
  }
  return (await res.json()) as T
}

export function fetchBootstrap(): Promise<BootstrapResponse> {
  return requestJSON<BootstrapResponse>('/api/bootstrap', { cache: 'no-store' })
}

export function patchDecisions(
  decisions: Record<string, Decision>,
): Promise<PatchDecisionsResponse> {
  return requestJSON<PatchDecisionsResponse>('/api/decisions', {
    method: 'PATCH',
    headers: STUDIO_HEADERS,
    body: JSON.stringify({ decisions }),
  })
}

export function patchRelabels(
  relabels: Record<string, string>,
): Promise<PatchRelabelsResponse> {
  return requestJSON<PatchRelabelsResponse>('/api/relabels', {
    method: 'PATCH',
    headers: STUDIO_HEADERS,
    body: JSON.stringify({ relabels }),
  })
}

export function importDecisions(
  payload: ImportDecisionsRequest,
): Promise<ImportDecisionsResponse> {
  return requestJSON<ImportDecisionsResponse>('/api/import', {
    method: 'POST',
    headers: STUDIO_HEADERS,
    body: JSON.stringify(payload),
  })
}

export const EXPORT_URL = '/api/export'

export function mediaUrl(relPath: string): string {
  const cleaned = relPath.replace(/^\/+/, '')
  return `/media/${cleaned
    .split('/')
    .map((seg) => encodeURIComponent(seg))
    .join('/')}`
}
