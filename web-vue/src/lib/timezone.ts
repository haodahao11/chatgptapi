const beijingDateTimeFormatter = new Intl.DateTimeFormat('zh-CN', {
  timeZone: 'Asia/Shanghai', year: 'numeric', month: '2-digit', day: '2-digit',
  hour: '2-digit', minute: '2-digit', second: '2-digit', hour12: false,
})

const beijingTimeFormatter = new Intl.DateTimeFormat('zh-CN', {
  timeZone: 'Asia/Shanghai', hour: '2-digit', minute: '2-digit', second: '2-digit', hour12: false,
})

export function parseTimestamp(value: unknown): Date | null {
  const raw = String(value ?? '').trim()
  if (!raw) return null
  const date = new Date(raw)
  return Number.isNaN(date.getTime()) ? null : date
}

export function formatBeijingDateTime(value: unknown, fallback = '-'): string {
  const date = parseTimestamp(value)
  return date ? beijingDateTimeFormatter.format(date) : fallback
}

export function formatBeijingTime(value: unknown, fallback = '-'): string {
  const date = parseTimestamp(value)
  return date ? beijingTimeFormatter.format(date) : fallback
}

export function formatBeijingDateParts(value: unknown): { date: string; time: string } | null {
  const date = parseTimestamp(value)
  if (!date) return null
  const parts = Object.fromEntries(beijingDateTimeFormatter.formatToParts(date).map((part) => [part.type, part.value]))
  return { date: `${parts.year}-${parts.month}-${parts.day}`, time: `${parts.hour}:${parts.minute}:${parts.second}` }
}
