import { defineStore } from 'pinia'
import { ref, shallowRef } from 'vue'
import { apiGet, apiPost, clearPanelToken, setPanelToken } from '@/api/client'

export type ToastKind = 'success' | 'error' | 'warning' | 'info'

export interface ToastItem {
  id: number
  kind: ToastKind
  title: string
  message?: string
}

export const useAppStore = defineStore('app', () => {
  const authed = ref(false)
  const authChecked = ref(false)
  const defaultPassword = ref(false)
  const sidebarCollapsed = ref(localStorage.getItem('wb-s2a-collapsed') === '1')
  const mobileSidebarOpen = ref(false)
  const theme = ref<'light' | 'dark' | 'system'>((localStorage.getItem('wb-theme') as any) || 'system')
  const activeRealm = ref<'cn' | 'intl'>('cn')
  const health = ref<any>(null)
  const toasts = ref<ToastItem[]>([])
  let toastSeq = 1

  // Shared stale-while-revalidate caches so switching sidebar tabs renders immediately
  // without waiting for cold network fetches.
  const cachedAccounts = shallowRef<any[]>([])
  const cachedProxySlots = shallowRef<any[]>([])
  const cachedSettings = shallowRef<any>(null)
  const cachedScheduler = shallowRef<any>(null)
  let accountsFetchedAt = 0
  let proxiesFetchedAt = 0
  let inflightAccountsReq: Promise<any[]> | null = null
  let inflightProxiesReq: Promise<any[]> | null = null

  function applyTheme(val: 'light' | 'dark' | 'system') {
    theme.value = val
    try {
      localStorage.setItem('wb-theme', val)
    } catch {}
    const isDark =
      val === 'dark' ||
      (val === 'system' && window.matchMedia && window.matchMedia('(prefers-color-scheme: dark)').matches)
    document.documentElement.classList.toggle('dark', isDark)
  }

  function cycleTheme() {
    const order: Array<'light' | 'dark' | 'system'> = ['light', 'dark', 'system']
    const next = order[(order.indexOf(theme.value) + 1) % order.length]
    applyTheme(next)
  }

  function toggleSidebar() {
    sidebarCollapsed.value = !sidebarCollapsed.value
    try {
      localStorage.setItem('wb-s2a-collapsed', sidebarCollapsed.value ? '1' : '0')
    } catch {}
  }

  function toast(kind: ToastKind, title: string, message?: string, duration = 3800) {
    const id = toastSeq++
    toasts.value.push({ id, kind, title, message })
    setTimeout(() => {
      toasts.value = toasts.value.filter((t) => t.id !== id)
    }, duration)
  }

  function dismissToast(id: number) {
    toasts.value = toasts.value.filter((t) => t.id !== id)
  }

  async function checkAuth() {
    try {
      const r = await apiGet('/panel/status', 8000)
      authed.value = Boolean(r?.authenticated ?? r?.ok ?? !r?.required)
      defaultPassword.value = Boolean(r?.is_default ?? r?.default_password)
    } catch {
      authed.value = false
    } finally {
      authChecked.value = true
    }
  }

  async function login(password: string, remember = true) {
    const r = await apiPost('/panel/login', { password, remember })
    if (r?.token) setPanelToken(r.token, remember)
    authed.value = true
    defaultPassword.value = Boolean(r?.is_default)
    await refreshHealth()
    return r
  }

  async function logout() {
    try {
      await apiPost('/panel/logout', {})
    } catch {}
    clearPanelToken()
    authed.value = false
    cachedAccounts.value = []
    cachedProxySlots.value = []
    cachedSettings.value = null
    cachedScheduler.value = null
    accountsFetchedAt = 0
    proxiesFetchedAt = 0
  }

  async function refreshHealth() {
    try {
      const h = await apiGet('/health', 6000)
      health.value = h
      if (h?.realm === 'cn' || h?.realm === 'intl') {
        activeRealm.value = h.realm
      }
    } catch {}
  }

  async function fetchAccounts(force = false): Promise<any[]> {
    const now = Date.now()
    if (!force && cachedAccounts.value.length > 0 && now - accountsFetchedAt < 4000) {
      return cachedAccounts.value
    }
    if (inflightAccountsReq) return inflightAccountsReq
    inflightAccountsReq = apiGet('/accounts?compact=1', 15000)
      .then((res) => {
        const list = res?.accounts || []
        cachedAccounts.value = list
        accountsFetchedAt = Date.now()
        return list
      })
      .finally(() => {
        inflightAccountsReq = null
      })
    return inflightAccountsReq
  }

  async function fetchProxySlots(force = false): Promise<any[]> {
    const now = Date.now()
    if (!force && cachedProxySlots.value.length > 0 && now - proxiesFetchedAt < 10000) {
      return cachedProxySlots.value
    }
    if (inflightProxiesReq) return inflightProxiesReq
    inflightProxiesReq = apiGet('/proxy/slots', 12000)
      .then((res) => {
        const list = res?.slots || []
        cachedProxySlots.value = list
        proxiesFetchedAt = Date.now()
        return list
      })
      .finally(() => {
        inflightProxiesReq = null
      })
    return inflightProxiesReq
  }

  function warmCoreCaches() {
    if (!authed.value) return
    fetchAccounts(false).catch(() => {})
    fetchProxySlots(false).catch(() => {})
    apiGet('/settings', 10000)
      .then((r) => {
        cachedSettings.value = r
      })
      .catch(() => {})
    apiGet('/scheduler', 10000)
      .then((r) => {
        cachedScheduler.value = r
      })
      .catch(() => {})
  }

  return {
    authed,
    authChecked,
    defaultPassword,
    sidebarCollapsed,
    mobileSidebarOpen,
    theme,
    activeRealm,
    health,
    toasts,
    cachedAccounts,
    cachedProxySlots,
    cachedSettings,
    cachedScheduler,
    applyTheme,
    cycleTheme,
    toggleSidebar,
    toast,
    dismissToast,
    checkAuth,
    login,
    logout,
    refreshHealth,
    fetchAccounts,
    fetchProxySlots,
    warmCoreCaches
  }
})
