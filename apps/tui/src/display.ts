// Terminal-safe, pure display helpers. They are the single place that strips
// escape/control sequences from untrusted control-plane strings and that
// measures/clips display width without splitting a wide glyph. No OpenTUI and
// no terminal access, so they are unit-testable offline.

// ANSI OSC (terminated by BEL or ST), CSI, and remaining single ESC sequences.
const OSC = /\u001b\][^\u0007\u001b]*(?:\u0007|\u001b\\)/g
const CSI = /\u001b\[[0-?]*[ -/]*[@-~]/g
const ESC_SEQUENCE = /\u001b[@-Z\\-_]?/g

// Format (Cf) code points that are not printable and are dropped. ZWJ is
// included, so a joiner sequence degrades to its safe component glyphs.
function isFormat(cp: number): boolean {
  return (
    (cp >= 0x200b && cp <= 0x200f) ||
    (cp >= 0x2028 && cp <= 0x202e) ||
    (cp >= 0x2060 && cp <= 0x206f) ||
    (cp >= 0xfff9 && cp <= 0xfffb) ||
    (cp >= 0x1d173 && cp <= 0x1d17a) ||
    cp === 0xe0001 ||
    (cp >= 0xe0020 && cp <= 0xe007f) ||
    cp === 0xfeff
  )
}

function isPrintable(cp: number): boolean {
  if (cp < 0x20) return false
  if (cp === 0x7f) return false
  if (cp >= 0x80 && cp <= 0x9f) return false
  if (cp >= 0xd800 && cp <= 0xdfff) return false
  if (isFormat(cp)) return false
  return true
}

// sanitize removes terminal control sequences and non-printables while keeping
// ordinary Unicode (CJK, accented letters, emoji) intact.
export function sanitize(value: string): string {
  const stripped = value.replace(OSC, "").replace(CSI, "").replace(ESC_SEQUENCE, "")
  let out = ""
  for (const char of stripped) {
    const cp = char.codePointAt(0)
    if (cp !== undefined && isPrintable(cp)) out += char
  }
  return out
}

function isCombining(cp: number): boolean {
  return (
    (cp >= 0x0300 && cp <= 0x036f) ||
    (cp >= 0x0483 && cp <= 0x0489) ||
    (cp >= 0x0591 && cp <= 0x05bd) ||
    (cp >= 0x0610 && cp <= 0x061a) ||
    (cp >= 0x064b && cp <= 0x065f) ||
    (cp >= 0x0670 && cp <= 0x0670) ||
    (cp >= 0x06d6 && cp <= 0x06dc) ||
    (cp >= 0x0730 && cp <= 0x074a) ||
    (cp >= 0x07a6 && cp <= 0x07b0) ||
    (cp >= 0x0900 && cp <= 0x0903) ||
    (cp >= 0x093a && cp <= 0x094f) ||
    (cp >= 0x0951 && cp <= 0x0957) ||
    (cp >= 0x1ab0 && cp <= 0x1aff) ||
    (cp >= 0x1dc0 && cp <= 0x1dff) ||
    (cp >= 0x20d0 && cp <= 0x20ff) ||
    (cp >= 0xfe00 && cp <= 0xfe0f) ||
    (cp >= 0xfe20 && cp <= 0xfe2f)
  )
}

function isWide(cp: number): boolean {
  return (
    (cp >= 0x1100 && cp <= 0x115f) ||
    (cp >= 0x2e80 && cp <= 0x303e) ||
    (cp >= 0x3041 && cp <= 0x33ff) ||
    (cp >= 0x3400 && cp <= 0x4dbf) ||
    (cp >= 0x4e00 && cp <= 0x9fff) ||
    (cp >= 0xa000 && cp <= 0xa4cf) ||
    (cp >= 0xac00 && cp <= 0xd7a3) ||
    (cp >= 0xf900 && cp <= 0xfaff) ||
    (cp >= 0xfe10 && cp <= 0xfe19) ||
    (cp >= 0xfe30 && cp <= 0xfe6f) ||
    (cp >= 0xff00 && cp <= 0xff60) ||
    (cp >= 0xffe0 && cp <= 0xffe6) ||
    (cp >= 0x1f300 && cp <= 0x1faff) ||
    (cp >= 0x20000 && cp <= 0x3fffd)
  )
}

function charWidth(cp: number): number {
  if (isCombining(cp)) return 0
  if (isWide(cp)) return 2
  return 1
}

// displayWidth counts terminal cells, treating wide CJK/emoji as two and
// combining marks/format characters as zero.
export function displayWidth(value: string): number {
  let total = 0
  for (const char of value) {
    const cp = char.codePointAt(0)
    if (cp !== undefined) total += charWidth(cp)
  }
  return total
}

// clip bounds a string to maxWidth cells. It never splits a wide glyph and
// appends an ellipsis when it actually shortens the value.
export function clip(value: string, maxWidth: number): string {
  if (maxWidth <= 0) return ""
  if (displayWidth(value) <= maxWidth) return value
  const limit = maxWidth - 1
  let out = ""
  let used = 0
  for (const char of value) {
    const cp = char.codePointAt(0)
    const width = cp === undefined ? 0 : charWidth(cp)
    if (used + width > limit) break
    out += char
    used += width
  }
  return `${out}\u2026`
}

// pad right-pads a display string to width cells (no-op when it already fits).
export function pad(value: string, width: number): string {
  const current = displayWidth(value)
  return current >= width ? value : value + " ".repeat(width - current)
}

// formatDuration renders an idle age compactly.
export function formatDuration(seconds: number): string {
  if (!Number.isFinite(seconds) || seconds < 0) return "N/A"
  if (seconds < 60) return `${Math.floor(seconds)}s`
  if (seconds < 3600) return `${Math.floor(seconds / 60)}m`
  if (seconds < 86400) return `${Math.floor(seconds / 3600)}h`
  return `${Math.floor(seconds / 86400)}d`
}

// formatTimestamp returns a sanitized UTC RFC3339 timestamp for display. It
// never consults the host clock, so rendered values stay deterministic.
export function formatTimestamp(timestamp: string): string {
  return sanitize(timestamp)
}

// shortHash is the 12-character session prefix used by the Sessions view.
export function shortHash(hash: string): string {
  return sanitize(hash).slice(0, 12)
}

// WindowLines is the visible slice of a longer body plus its clamping metadata.
export interface WindowLines {
  visible: string[]
  offset: number
  maxOffset: number
  total: number
}

// windowLines returns the height-sized viewport at offset, clamped to the
// content. It is the single definition of "scroll by one line" for the
// Overview and Settings bodies; headers/footers stay outside this window.
export function windowLines(lines: string[], height: number, offset: number): WindowLines {
  const total = lines.length
  const size = Math.max(0, Math.floor(height))
  const maxOffset = Math.max(0, total - size)
  const clamped = Math.min(Math.max(0, Math.floor(offset)), maxOffset)
  return { visible: lines.slice(clamped, clamped + size), offset: clamped, maxOffset, total }
}
