import assert from 'node:assert/strict'
import fs from 'node:fs'
import path from 'node:path'
import test from 'node:test'
import vm from 'node:vm'

const HTML_PATH = path.resolve(import.meta.dirname, '../../review.html')

function extractScript(): string {
  const html = fs.readFileSync(HTML_PATH, 'utf8')
  const match = html.match(/<script>([\s\S]*?)<\/script>/)
  assert.ok(match, 'review.html should contain an inline <script> block')
  return match[1]
}

interface MockEl {
  tagName: string
  textContent: string
  value: string
  hidden: boolean
  disabled: boolean
  checked: boolean
  open: boolean
  href: string
  download: string
  className: string
  scrollTop: number
  currentTime: number
  duration: number
  playbackRate: number
  paused: boolean
  videoWidth: number
  videoHeight: number
  style: Record<string, string>
  dataset: Record<string, string>
  classList: {
    add: (..._args: string[]) => void
    remove: (..._args: string[]) => void
    toggle: (..._args: unknown[]) => void
    contains: (_arg: string) => boolean
  }
  children: MockEl[]
  options: MockEl[]
  selectedOptions: MockEl[]
  onclick: ((...args: unknown[]) => unknown) | null
  onchange: ((...args: unknown[]) => unknown) | null
  append: (...items: unknown[]) => void
  appendChild: (item: unknown) => unknown
  replaceChildren: (...items: unknown[]) => void
  remove: () => void
  focus: () => void
  blur: () => void
  click: () => void
  setAttribute: (_k: string, _v: string) => void
  getAttribute: (_k: string) => string | null
  removeAttribute: (_k: string) => void
  addEventListener: (_k: string, _fn: unknown) => void
  load: () => void
  pause: () => void
  play: () => Promise<void>
  scrollIntoView: () => void
  querySelector: (_sel: string) => MockEl | null
  querySelectorAll: (_sel: string) => MockEl[]
  getContext: () => Record<string, unknown>
  getBoundingClientRect: () => { width: number; height: number; left: number; top: number }
}

function makeEl(tag = 'DIV'): MockEl {
  const el: MockEl = {
    tagName: tag.toUpperCase(),
    textContent: '',
    value: '',
    hidden: false,
    disabled: false,
    checked: false,
    open: false,
    href: '',
    download: '',
    className: '',
    scrollTop: 0,
    currentTime: 0,
    duration: 1,
    playbackRate: 1,
    paused: true,
    videoWidth: 160,
    videoHeight: 120,
    style: {},
    dataset: {},
    classList: {
      add: () => {},
      remove: () => {},
      toggle: () => {},
      contains: () => false,
    },
    children: [],
    options: [],
    selectedOptions: [],
    onclick: null,
    onchange: null,
    append: (...items: unknown[]) => {
      for (const it of items) {
        if (it && typeof it === 'object') {
          el.children.push(it as MockEl)
          if ((it as MockEl).tagName === 'OPTION') el.options.push(it as MockEl)
        }
      }
    },
    appendChild: (item: unknown) => {
      el.append(item)
      return item
    },
    replaceChildren: (...items: unknown[]) => {
      el.children = []
      el.options = []
      el.append(...items)
    },
    remove: () => {},
    focus: () => {},
    blur: () => {},
    click: () => {
      if (el.onclick) el.onclick()
    },
    setAttribute: () => {},
    getAttribute: () => null,
    removeAttribute: () => {},
    addEventListener: () => {},
    load: () => {},
    pause: () => {
      el.paused = true
    },
    play: async () => {
      el.paused = false
    },
    scrollIntoView: () => {},
    querySelector: () => null,
    querySelectorAll: () => [],
    getContext: () => ({
      clearRect: () => {},
      strokeRect: () => {},
      fillRect: () => {},
      fillText: () => {},
      beginPath: () => {},
      moveTo: () => {},
      lineTo: () => {},
      stroke: () => {},
    }),
    getBoundingClientRect: () => ({ width: 160, height: 120, left: 0, top: 0 }),
  }
  return el
}

function mountReview(initialRow: Record<string, unknown>, confirmImpl: (msg: string) => boolean) {
  const elements = new Map<string, MockEl>()
  const getEl = (id: string): MockEl => {
    let el = elements.get(id)
    if (!el) {
      el = makeEl(id === 'video' ? 'video' : id === 'overlay' ? 'canvas' : id === 'session' || id === 'state' || id === 'movement-filter' || id === 'session-filter' || id === 'relabel-select' || id === 'speed' ? 'select' : 'div')
      if (id === 'state' || id === 'movement-filter' || id === 'session-filter') el.value = 'all'
      if (id === 'speed') el.value = '1'
      elements.set(id, el)
    }
    return el
  }

  let lastExportText = ''
  const confirmCalls: string[] = []
  const sessionsData = [
    {
      session_id: 'WOD-S1',
      day: '2026-12-16',
      title: 'Test',
      note: '',
      train_status_code: 'pending',
      train_status_label: '대기',
      rows: [initialRow],
    },
  ]

  const src = extractScript()
    .replace('__DATA__', JSON.stringify(sessionsData))
    .replace('__MOVEMENTS__', JSON.stringify(['Clean & Jerk', 'Deadlift', 'Thruster', 'Rest']))
    .replace('__PRED_META__', JSON.stringify({ mode: '', classes: [] }))

  const fakeDoc = {
    getElementById: (id: string) => getEl(id),
    createElement: (tag: string) => makeEl(tag),
    createTextNode: (text: string) => ({ textContent: text }),
    body: makeEl('body'),
    onkeydown: null,
  }
  const fakeWindow = {
    onbeforeunload: null,
    addEventListener: () => {},
  }
  class FakeBlob {
    textValue: string
    constructor(parts: unknown[]) {
      this.textValue = parts.map((p) => String(p)).join('')
    }
  }
  const fakeURL = {
    createObjectURL: (blob: FakeBlob) => {
      lastExportText = blob.textValue
      return 'blob:mock'
    },
    revokeObjectURL: () => {},
  }
  class FakeOption {
    textContent: string
    value: string
    tagName = 'OPTION'
    constructor(text = '', value = '') {
      this.textContent = text
      this.value = value
    }
  }
  const ctx = vm.createContext({
    document: fakeDoc,
    window: fakeWindow,
    confirm: (msg: string) => {
      confirmCalls.push(msg)
      return confirmImpl(msg)
    },
    Option: FakeOption,
    Blob: FakeBlob,
    URL: fakeURL,
    setTimeout,
    clearTimeout,
    console,
  })
  vm.runInContext(src, ctx)

  async function importJson(payload: unknown) {
    const fileEl = getEl('file')
    assert.ok(fileEl.onchange, 'file input onchange should be registered')
    await fileEl.onchange({
      target: {
        value: 'mock.json',
        files: [{ text: async () => JSON.stringify(payload) }],
      },
    })
  }

  function exportJson(): {
    version: number
    decisions: Record<string, string>
    relabels: Record<string, string>
    relabels_complete: boolean
  } {
    lastExportText = ''
    getEl('save').click()
    assert.ok(lastExportText, 'save button should export JSON')
    return JSON.parse(lastExportText)
  }

  return {
    importJson,
    exportJson,
    confirmCalls,
    messageText: () => getEl('message').textContent,
  }
}

function relabeledRow() {
  return {
    id: 'r1',
    movement: 'Deadlift',
    original_movement: 'Clean & Jerk',
    relabeled: true,
    decision: 'reject',
    start_sec: 0,
    end_sec: 1,
    clip_start_sec: 0,
    clip_end_sec: 1,
    core_offset_start: 0,
    core_offset_end: 1,
    clip: 'sessions/WOD-S1/clips/r1.mp4',
    sample_kind: 'rep',
    confirmation_status: 'unconfirmed',
    tracking_boxes: 1,
    rest_source: '',
    anchors: [],
    qa_preview: '',
    pred_movement: '',
    pred_top2: '',
    pred_trained: false,
  }
}

test('E04 static review.html: full backup restore clears omitted relabel back to original movement', async () => {
  const app = mountReview(relabeledRow(), () => true)
  await app.importJson({ version: 2, decisions: { r1: 'accept' }, relabels: {}, relabels_complete: true })
  assert.equal(app.confirmCalls.length, 1)
  const out = app.exportJson()
  assert.equal(out.decisions.r1, 'accept')
  assert.equal(out.relabels.r1, '')
  assert.equal(out.relabels_complete, true)
})

test('E04 static review.html: relabel-only change triggers confirm prompt and respects cancel', async () => {
  const row = { ...relabeledRow(), decision: 'accept' }
  const cancelled = mountReview(row, () => false)
  await cancelled.importJson({ version: 2, decisions: { r1: 'accept' }, relabels: { r1: 'Thruster' } })
  assert.equal(cancelled.confirmCalls.length, 1)
  assert.match(cancelled.confirmCalls[0], /종목 교정 1개/)
  assert.equal(cancelled.exportJson().relabels.r1, 'Deadlift')

  const confirmed = mountReview(row, () => true)
  await confirmed.importJson({ version: 2, decisions: { r1: 'accept' }, relabels: { r1: 'Thruster' } })
  assert.equal(confirmed.confirmCalls.length, 1)
  assert.equal(confirmed.exportJson().relabels.r1, 'Thruster')
})

test('E04 static review.html: malformed relabel value or non-boolean relabels_complete rejects entire file', async () => {
  const app = mountReview(relabeledRow(), () => true)
  await app.importJson({ version: 2, decisions: { r1: 'accept' }, relabels: { r1: 7 } })
  let out = app.exportJson()
  assert.equal(out.decisions.r1, 'reject')
  assert.equal(out.relabels.r1, 'Deadlift')

  await app.importJson({ version: 2, decisions: { r1: 'accept' }, relabels: {}, relabels_complete: 'false' })
  out = app.exportJson()
  assert.equal(out.decisions.r1, 'reject')
  assert.equal(out.relabels.r1, 'Deadlift')
})

test('E04 static review.html: legacy partial backup without relabels_complete preserves existing relabel', async () => {
  const app = mountReview(relabeledRow(), () => true)
  await app.importJson({ version: 2, decisions: { r1: 'accept' }, relabels: {} })
  const out = app.exportJson()
  assert.equal(out.decisions.r1, 'accept')
  assert.equal(out.relabels.r1, 'Deadlift')
})
