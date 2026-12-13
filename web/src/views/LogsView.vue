<template>
  <AppLayout>
    <div class="space-y-4">
      <!-- Filter Toolbar -->
      <div class="card p-4">
        <div class="flex flex-wrap items-center justify-between gap-3">
          <div class="flex flex-wrap items-center gap-2">
            <div class="tabs">
              <button
                v-for="lv in ['', 'INFO', 'WARN', 'ERROR']"
                :key="lv"
                type="button"
                class="tab px-3 py-1 text-xs"
                :class="{ 'tab-active': level === lv }"
                @click="level = lv"
              >
                {{ lv || '全部级别' }}
              </button>
            </div>
            <input
              v-model="keyword"
              type="search"
              class="input w-56 py-1.5 text-xs"
              placeholder="过滤关键词（403 / 12153 / 账号）..."
            />
          </div>
          <div class="flex flex-wrap items-center gap-2">
            <button
              type="button"
              class="btn btn-secondary btn-sm"
              @click="togglePause"
            >
              {{ paused ? '继续接收' : '暂停滚屏' }}
            </button>
            <label class="flex cursor-pointer items-center gap-1.5 text-xs text-gray-600 dark:text-gray-300">
              <input v-model="autoScroll" type="checkbox" class="rounded text-primary-600" />
              自动滚底
            </label>
            <button type="button" class="btn btn-secondary btn-sm" :disabled="loading" @click="loadLogs(true)">
              <RefreshCw class="h-3.5 w-3.5" :class="{ 'animate-spin': loading }" /> 刷新
            </button>
            <button type="button" class="btn btn-danger btn-sm" @click="clearLogs">
              <Trash2 class="h-3.5 w-3.5" /> 清空
            </button>
          </div>
        </div>
      </div>

      <!-- Smooth Light/Dark Adaptive Log Viewer -->
      <div class="card overflow-hidden">
        <div class="card-header flex items-center justify-between py-3">
          <span class="flex items-center gap-2 font-mono text-xs font-semibold text-gray-700 dark:text-gray-200">
            <span
              class="h-2 w-2 rounded-full"
              :class="paused ? 'bg-gray-400' : sseConnected ? 'bg-emerald-500' : 'bg-amber-400'"
            />
            wb-gateway.log · 显示最新 {{ visibleLogs.length }} / {{ filteredCount }} 条
          </span>
          <span class="text-xs text-gray-400">
            {{ paused ? '已暂停实时追加' : sseConnected ? 'SSE 增量推送中（零重放）' : '连接中...' }}
          </span>
        </div>
        <div
          ref="scrollBox"
          class="h-[64vh] min-h-[360px] overflow-y-auto bg-white p-3 font-mono text-xs leading-relaxed text-gray-800 dark:bg-dark-900 dark:text-gray-200"
        >
          <div v-if="!visibleLogs.length" class="py-16 text-center text-gray-400">
            {{ loading ? '正在加载日志...' : '暂无日志记录' }}
          </div>
          <div
            v-for="line in visibleLogs"
            :key="line.id"
            class="flex items-start gap-2 rounded-lg px-2 py-0.5 hover:bg-gray-50 dark:hover:bg-dark-800/70"
          >
            <span class="shrink-0 text-gray-400">{{ line.t }}</span>
            <span
              class="shrink-0 rounded px-1.5 py-0.5 text-[10px] font-semibold"
              :class="
                line.level === 'ERROR'
                  ? 'bg-red-100 text-red-700 dark:bg-red-900/30 dark:text-red-300'
                  : line.level === 'WARN'
                    ? 'bg-amber-100 text-amber-700 dark:bg-amber-900/30 dark:text-amber-300'
                    : 'bg-primary-100 text-primary-700 dark:bg-primary-900/30 dark:text-primary-300'
              "
            >
              {{ line.level }}
            </span>
            <span
              v-if="line.tag"
              class="shrink-0 rounded bg-gray-100 px-1.5 py-0.5 text-[10px] text-gray-600 dark:bg-dark-700 dark:text-gray-300"
            >
              {{ line.tag }}
            </span>
            <span class="min-w-0 flex-1 break-all whitespace-pre-wrap">{{ line.msg }}</span>
          </div>
        </div>
      </div>
    </div>
  </AppLayout>
</template>

<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, ref, shallowRef } from 'vue'
import { RefreshCw, Trash2 } from 'lucide-vue-next'
import AppLayout from '@/components/layout/AppLayout.vue'
import { apiGet, apiPost, getPanelToken } from '@/api/client'
import { useAppStore } from '@/stores/app'

interface LogRow {
  id: number
  t: string
  level: string
  tag: string
  msg: string
  searchHay: string
}

const MAX_BUFFER = 500
const MAX_RENDER = 250

const app = useAppStore()
// Use shallowRef so Vue never deep-proxies hundreds of log objects
const entries = shallowRef<LogRow[]>([])
const level = ref('')
const keyword = ref('')
const autoScroll = ref(true)
const paused = ref(false)
const loading = ref(false)
const sseConnected = ref(false)
const scrollBox = ref<HTMLElement | null>(null)

let es: EventSource | null = null
let latestId = 0
let pendingQueue: LogRow[] = []
let flushTimer: number | null = null
let seqFallback = 1

function normalizeLog(raw: any): LogRow {
  const id = Number(raw?.id || 0) || -(seqFallback++)
  const tsRaw = String(raw?.time || raw?.ts || '')
  let t = tsRaw
  if (tsRaw.includes('T')) t = tsRaw.split('T')[1].slice(0, 8)
  else if (tsRaw.includes(' ')) t = tsRaw.split(' ')[1].slice(0, 8)
  else t = tsRaw.slice(0, 8)
  const lv = String(raw?.level || 'INFO').toUpperCase()
  const tag = String(raw?.tag || raw?.module || '')
  const msg = String(raw?.msg || raw?.message || '')
  return {
    id,
    t,
    level: lv,
    tag,
    msg,
    searchHay: `${tag} ${msg}`.toLowerCase()
  }
}

const filteredAll = computed(() => {
  const kw = keyword.value.trim().toLowerCase()
  const lv = level.value
  const list = entries.value
  if (!lv && !kw) return list
  return list.filter((l) => {
    if (lv && l.level !== lv) return false
    if (kw && !l.searchHay.includes(kw)) return false
    return true
  })
})

const filteredCount = computed(() => filteredAll.value.length)
const visibleLogs = computed(() => {
  const list = filteredAll.value
  return list.length > MAX_RENDER ? list.slice(list.length - MAX_RENDER) : list
})

function scrollToBottom() {
  if (!autoScroll.value || paused.value || !scrollBox.value) return
  nextTick(() => {
    if (scrollBox.value) scrollBox.value.scrollTop = scrollBox.value.scrollHeight
  })
}

function flushPending() {
  flushTimer = null
  if (!pendingQueue.length) return
  const batch = pendingQueue
  pendingQueue = []
  if (paused.value) return
  const merged = entries.value.concat(batch)
  entries.value = merged.length > MAX_BUFFER ? merged.slice(merged.length - MAX_BUFFER) : merged
  scrollToBottom()
}

function scheduleFlush() {
  if (flushTimer !== null) return
  // Batch SSE pushes every 180ms so bursts never freeze the main thread
  flushTimer = window.setTimeout(flushPending, 180)
}

function disconnectSSE() {
  if (es) {
    es.close()
    es = null
  }
  sseConnected.value = false
}

function connectSSE(sinceId: number) {
  disconnectSSE()
  const tok = getPanelToken()
  const qs = new URLSearchParams({ stream: '1', since_id: String(Math.max(0, sinceId)) })
  if (tok) qs.set('token', tok)
  es = new EventSource(`/logs?${qs.toString()}`)
  es.onopen = () => {
    sseConnected.value = true
  }
  es.onmessage = (ev) => {
    try {
      const raw = JSON.parse(ev.data)
      if (!raw || !(raw.msg || raw.message)) return
      const row = normalizeLog(raw)
      if (row.id > 0 && row.id <= latestId) return
      if (row.id > latestId) latestId = row.id
      pendingQueue.push(row)
      if (pendingQueue.length > MAX_BUFFER) {
        pendingQueue = pendingQueue.slice(pendingQueue.length - MAX_BUFFER)
      }
      scheduleFlush()
    } catch {}
  }
  es.onerror = () => {
    sseConnected.value = false
  }
}

async function loadLogs(manual = false) {
  loading.value = true
  const t0 = Date.now()
  try {
    const r = await apiGet(`/logs?limit=${MAX_RENDER}`, 12000)
    const rawList = r?.logs || r?.entries || []
    const rows = rawList.map(normalizeLog)
    entries.value = rows.length > MAX_BUFFER ? rows.slice(rows.length - MAX_BUFFER) : rows
    latestId = Number(r?.latest_id || r?.max_id || (rows.length ? rows[rows.length - 1].id : 0)) || 0
    scrollToBottom()
    connectSSE(latestId)
    if (manual) {
      const elapsed = Date.now() - t0
      if (elapsed < 400) await new Promise((res) => setTimeout(res, 400 - elapsed))
      app.toast('success', '日志已刷新', `当前缓存 ${entries.value.length} 条`)
    }
  } finally {
    loading.value = false
  }
}

function togglePause() {
  paused.value = !paused.value
  if (!paused.value) {
    loadLogs()
  }
}

async function clearLogs() {
  try {
    await apiPost('/logs/clear', {})
    entries.value = []
    pendingQueue = []
    app.toast('success', '日志已清空')
  } catch (e: any) {
    app.toast('error', '清空失败', e?.message)
  }
}

onMounted(loadLogs)

onBeforeUnmount(() => {
  disconnectSSE()
  if (flushTimer !== null) clearTimeout(flushTimer)
})
</script>
