const TOKEN_KEY = 'wb-proxy-panel-token'
const REMEMBER_KEY = 'wb-proxy-panel-remember'

export function getPanelToken(): string {
  try {
    return sessionStorage.getItem(TOKEN_KEY) || localStorage.getItem(TOKEN_KEY) || ''
  } catch {
    return ''
  }
}

export function setPanelToken(token: string, remember = true) {
  try {
    sessionStorage.removeItem(TOKEN_KEY)
    localStorage.removeItem(TOKEN_KEY)
    if (!token) return
    if (remember) {
      localStorage.setItem(TOKEN_KEY, token)
      localStorage.setItem(REMEMBER_KEY, '1')
    } else {
      sessionStorage.setItem(TOKEN_KEY, token)
      localStorage.removeItem(REMEMBER_KEY)
    }
  } catch {}
}

export function clearPanelToken() {
  setPanelToken('')
}

function authHeaders(extra: Record<string, string> = {}): Record<string, string> {
  const h: Record<string, string> = { Accept: 'application/json', ...extra }
  const tok = getPanelToken()
  if (tok) h['X-Panel-Token'] = tok
  return h
}

export class ApiError extends Error {
  status: number
  constructor(message: string, status = 0) {
    super(message)
    this.status = status
  }
}

async function parseResp(res: Response) {
  const text = await res.text()
  let data: any = {}
  if (text) {
    try {
      data = JSON.parse(text)
    } catch {
      data = { raw: text }
    }
  }
  if (!res.ok) {
    const msg =
      (data && data.error && (data.error.message || data.error)) ||
      data?.msg ||
      data?.message ||
      `HTTP ${res.status}`
    throw new ApiError(String(msg), res.status)
  }
  return data
}

export async function apiGet<T = any>(url: string, timeoutMs = 15000): Promise<T> {
  const ctrl = new AbortController()
  const timer = setTimeout(() => ctrl.abort(), timeoutMs)
  try {
    const res = await fetch(url, {
      method: 'GET',
      credentials: 'same-origin',
      cache: 'no-store',
      headers: authHeaders(),
      signal: ctrl.signal
    })
    return await parseResp(res)
  } finally {
    clearTimeout(timer)
  }
}

export async function apiPost<T = any>(url: string, body: any = {}, timeoutMs = 60000): Promise<T> {
  const ctrl = new AbortController()
  const timer = setTimeout(() => ctrl.abort(), timeoutMs)
  try {
    const res = await fetch(url, {
      method: 'POST',
      credentials: 'same-origin',
      headers: authHeaders({ 'Content-Type': 'application/json' }),
      body: JSON.stringify(body),
      signal: ctrl.signal
    })
    return await parseResp(res)
  } finally {
    clearTimeout(timer)
  }
}

export async function apiUpload<T = any>(url: string, formData: FormData, timeoutMs = 120000): Promise<T> {
  const ctrl = new AbortController()
  const timer = setTimeout(() => ctrl.abort(), timeoutMs)
  try {
    const res = await fetch(url, {
      method: 'POST',
      credentials: 'same-origin',
      headers: authHeaders(),
      body: formData,
      signal: ctrl.signal
    })
    return await parseResp(res)
  } finally {
    clearTimeout(timer)
  }
}

export function fmtCompact(n: number | null | undefined): string {
  const v = Number(n || 0)
  if (!Number.isFinite(v)) return '0'
  if (Math.abs(v) >= 1e9) return (v / 1e9).toFixed(2) + 'B'
  if (Math.abs(v) >= 1e6) return (v / 1e6).toFixed(2) + 'M'
  if (Math.abs(v) >= 1e3) return (v / 1e3).toFixed(1) + 'K'
  return Math.round(v).toLocaleString()
}

export function fmtCNY(n: number | null | undefined): string {
  const v = Number(n || 0)
  if (!Number.isFinite(v)) return '¥0.00'
  const sign = v < 0 ? '-' : ''
  const abs = Math.abs(v)
  if (abs >= 1e6) return `${sign}¥${(abs / 1e6).toFixed(2)}M`
  if (abs >= 1e3) return `${sign}¥${(abs / 1e3).toFixed(2)}K`
  return `${sign}¥${abs.toFixed(2)}`
}

export function fmtTimeShort(iso?: string): string {
  if (!iso) return '—'
  return String(iso).replace('T', ' ').slice(5, 19)
}

export function fmtLeft(sec?: number | null): string {
  const s = Math.max(0, Math.floor(Number(sec || 0)))
  if (s <= 0) return ''
  if (s < 60) return `${s}s`
  if (s < 3600) return `${Math.floor(s / 60)}m`
  const h = Math.floor(s / 3600)
  const m = Math.floor((s % 3600) / 60)
  return m > 0 ? `${h}h ${m}m` : `${h}h`
}
