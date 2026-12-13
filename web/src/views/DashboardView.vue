<template>
  <AppLayout>
    <div class="space-y-6">
      <!-- Corrupt settings.json safety banner (v2.3.10) -->
      <div
        v-if="app.health?.settings_parse_error"
        class="rounded-xl border border-red-300 bg-red-50 px-4 py-3 text-xs text-red-700 dark:border-red-800/70 dark:bg-red-950/40 dark:text-red-300"
      >
        <b>配置文件解析异常（已自动保护原文件，拒绝回退默认密码）：</b>
        <span class="font-mono">{{ app.health.settings_parse_error }}</span>
      </div>

      <!-- Row 1: Sub2API Core 4 Stat Cards -->
      <div class="grid grid-cols-2 gap-4 lg:grid-cols-4">
        <!-- WB Accounts -->
        <div class="card p-4">
          <div class="flex items-center gap-3">
            <div class="rounded-lg bg-primary-100 p-2.5 dark:bg-primary-900/30">
              <Users class="h-5 w-5 text-primary-600 dark:text-primary-400" />
            </div>
            <div class="min-w-0">
              <p class="text-xs font-medium text-gray-500 dark:text-dark-400">WB 账号池</p>
              <p class="text-xl font-bold text-gray-900 dark:text-white">
                {{ stats.ready }}
                <span class="text-sm font-normal text-gray-400">/ {{ stats.total }}</span>
              </p>
              <p class="truncate text-xs">
                <span class="text-emerald-600 dark:text-emerald-400">{{ stats.ready }} 就绪</span>
                <span
                  v-if="stats.coolingTotal > 0"
                  class="ml-1.5 text-amber-600 dark:text-amber-400"
                  :title="stats.coolingTooltip"
                >
                  {{ stats.coolingTotal }} 冷却
                </span>
                <span v-if="stats.revoked > 0" class="ml-1.5 text-red-500">
                  {{ stats.revoked }} 失效
                </span>
                <span v-if="stats.disabled > 0" class="ml-1.5 text-gray-500 dark:text-dark-400">
                  {{ stats.disabled }} 停用
                </span>
                <span v-if="stats.other > 0" class="ml-1.5 text-gray-500 dark:text-dark-400">
                  {{ stats.other }} 异常
                </span>
              </p>
            </div>
          </div>
        </div>

        <!-- Real-time Concurrency, RPM & TPM (v2.6.0 live load) -->
        <div class="card p-4">
          <div class="flex items-center gap-3">
            <div class="rounded-lg bg-violet-100 p-2.5 dark:bg-violet-900/30">
              <Zap class="h-5 w-5 text-violet-600 dark:text-violet-400" />
            </div>
            <div class="min-w-0 flex-1">
              <p class="text-xs font-medium text-gray-500 dark:text-dark-400">实时并发 / 池总容量</p>
              <p class="text-xl font-bold text-gray-900 dark:text-white">
                {{ app.health?.inflight ?? 0 }}
                <span class="text-sm font-normal text-gray-400">
                  / {{ totalCapacity }}
                </span>
              </p>
              <p
                class="truncate text-xs font-medium"
                :title="`近60秒实时负载 · 可调度 ${stats.ready} 号 · uTLS: ${app.health?.tls_profile || 'chrome'}`"
              >
                <span class="text-violet-600 dark:text-violet-400">
                  RPM {{ fmtCompact(app.health?.rpm ?? 0) }}
                </span>
                <span class="mx-1 text-gray-300 dark:text-dark-600">·</span>
                <span class="text-primary-600 dark:text-primary-400">
                  TPM {{ fmtCompact(app.health?.tpm ?? 0) }}
                </span>
              </p>
            </div>
          </div>
        </div>

        <!-- Today Requests -->
        <div class="card p-4">
          <div class="flex items-center gap-3">
            <div class="rounded-lg bg-emerald-100 p-2.5 dark:bg-emerald-900/30">
              <Activity class="h-5 w-5 text-emerald-600 dark:text-emerald-400" />
            </div>
            <div class="min-w-0">
              <p class="text-xs font-medium text-gray-500 dark:text-dark-400">今日请求</p>
              <p class="text-xl font-bold text-gray-900 dark:text-white">
                {{ fmtCompact(todaySummary?.requests ?? 0) }}
              </p>
              <p class="truncate text-xs text-gray-500 dark:text-dark-400">
                成功率 {{ successRateText }} · 缓存 {{ cacheHitText }}
              </p>
            </div>
          </div>
        </div>

        <!-- Today Tokens, CNY Cost & Credits (Sub2API style) -->
        <div class="card p-4">
          <div class="flex items-center gap-3">
            <div class="rounded-lg bg-amber-100 p-2.5 dark:bg-amber-900/30">
              <Coins class="h-5 w-5 text-amber-600 dark:text-amber-400" />
            </div>
            <div class="min-w-0 flex-1">
              <p class="text-xs font-medium text-gray-500 dark:text-dark-400">今日 Token / 价值</p>
              <p class="text-xl font-bold text-gray-900 dark:text-white">
                {{ fmtCompact(todaySummary?.total_tokens ?? 0) }}
              </p>
              <p class="truncate text-xs font-medium" :title="tokenValueTooltip">
                <span class="text-emerald-600 dark:text-emerald-400" :title="todayCostTooltip">
                  {{ fmtCNY(todaySummary?.cost_cny ?? 0) }}
                </span>
                <span class="mx-1 text-gray-300 dark:text-dark-600">/</span>
                <span class="text-orange-500 dark:text-orange-400" :title="allTimeCostTooltip">
                  累 {{ fmtCNY(allTimeSummary?.cost_cny ?? 0) }}
                </span>
                <span class="mx-1 text-gray-300 dark:text-dark-600">/</span>
                <span class="text-gray-500 dark:text-dark-400" :title="creditsTooltip">
                  余 {{ fmtCompact(stats.availCredits) }}
                </span>
              </p>
            </div>
          </div>
        </div>
      </div>

      <!-- Row 2: Secondary Stats (Realm Switch, Checkin Status, Avg TTFT, Proxy Slots) -->
      <div class="grid grid-cols-1 gap-4 lg:grid-cols-3">
        <!-- Default Realm & Quick Actions -->
        <div class="card p-5">
          <div class="mb-3 flex items-center justify-between">
            <h3 class="text-sm font-semibold text-gray-900 dark:text-white">默认出口与快捷操作</h3>
            <span class="badge badge-primary">
              {{ app.activeRealm === 'cn' ? '国内版 CN' : '国际版 Intl' }}
            </span>
          </div>
          <p class="mb-4 text-xs text-gray-500 dark:text-dark-400">
            纯 Go 独立转发引擎 · 单号隔离连接池 · 403 单号 24h 冷却不连坐
          </p>
          <div class="flex flex-wrap gap-2">
            <button type="button" class="btn btn-primary btn-sm" @click="router.push('/accounts')">
              <Users class="h-3.5 w-3.5" />
              管理 WB 账号
            </button>
            <button
              type="button"
              class="btn btn-secondary btn-sm"
              :disabled="checkinBusy"
              @click="quickCheckin"
            >
              <Sparkles class="h-3.5 w-3.5" />
              {{ checkinBusy ? '签到中...' : '一键加油站签到' }}
            </button>
            <button
              type="button"
              class="btn btn-secondary btn-sm"
              :disabled="realmBusy"
              @click="toggleRealm"
            >
              <ArrowLeftRight class="h-3.5 w-3.5" />
              切换{{ app.activeRealm === 'cn' ? '国际版' : '国内版' }}
            </button>
          </div>
        </div>

        <!-- Checkin & Account Health Breakdown -->
        <div class="card p-5">
          <div class="mb-3 flex items-center justify-between">
            <h3 class="text-sm font-semibold text-gray-900 dark:text-white">账号健康与今日签到</h3>
            <span class="text-xs text-gray-400">{{ stats.total }} 个账号</span>
          </div>
          <div class="space-y-3">
            <div>
              <div class="mb-1 flex justify-between text-xs">
                <span class="text-gray-600 dark:text-gray-300">健康可用率</span>
                <span class="font-mono font-semibold text-gray-900 dark:text-white">
                  {{ stats.ready }} / {{ stats.total }} ({{ stats.readyPct }}%)
                </span>
              </div>
              <div class="progress">
                <div
                  class="h-full rounded-full bg-gradient-to-r from-primary-500 to-emerald-500 transition-all"
                  :style="{ width: stats.readyPct + '%' }"
                />
              </div>
            </div>
            <div>
              <div class="mb-1 flex justify-between text-xs">
                <span class="text-gray-600 dark:text-gray-300">今日已签到</span>
                <span class="font-mono font-semibold text-gray-900 dark:text-white">
                  {{ stats.checkedToday }} / {{ stats.enabled }}
                </span>
              </div>
              <div class="progress">
                <div
                  class="h-full rounded-full bg-gradient-to-r from-amber-400 to-amber-500 transition-all"
                  :style="{ width: stats.checkedPct + '%' }"
                />
              </div>
            </div>
          </div>
        </div>

        <!-- Live RPM / TPM / Latency & Proxy Pool Summary (v2.6.0) -->
        <div class="card p-5">
          <div class="mb-3 flex items-center justify-between">
            <div class="flex items-center gap-2">
              <h3 class="text-sm font-semibold text-gray-900 dark:text-white">实时负载与性能</h3>
              <span class="inline-flex items-center gap-1 rounded-full bg-emerald-50 px-2 py-0.5 text-[10px] font-medium text-emerald-700 dark:bg-emerald-950/40 dark:text-emerald-300">
                <span class="h-1.5 w-1.5 animate-pulse rounded-full bg-emerald-500" />
                60s 滑窗
              </span>
            </div>
            <button
              type="button"
              class="text-xs font-medium text-primary-600 hover:underline dark:text-primary-400"
              @click="router.push('/proxies')"
            >
              代理 ({{ proxyCount }}) →
            </button>
          </div>
          <div class="grid grid-cols-2 gap-2.5">
            <div class="rounded-xl bg-gray-50 p-2.5 dark:bg-dark-800/70">
              <div class="text-[11px] text-gray-500 dark:text-dark-400">实时 RPM (请求/分)</div>
              <div class="mt-0.5 font-mono text-base font-bold text-violet-600 dark:text-violet-400">
                {{ Number(app.health?.rpm ?? 0).toLocaleString() }}
              </div>
            </div>
            <div class="rounded-xl bg-gray-50 p-2.5 dark:bg-dark-800/70">
              <div class="text-[11px] text-gray-500 dark:text-dark-400">实时 TPM (Token/分)</div>
              <div class="mt-0.5 font-mono text-base font-bold text-primary-600 dark:text-primary-400">
                {{ fmtCompact(app.health?.tpm ?? 0) }}
              </div>
            </div>
            <div class="rounded-xl bg-gray-50 p-2.5 dark:bg-dark-800/70">
              <div class="text-[11px] text-gray-500 dark:text-dark-400">聊天并发占用</div>
              <div class="mt-0.5 font-mono text-sm font-bold text-gray-900 dark:text-white">
                {{ app.health?.active_chats ?? app.health?.inflight ?? 0 }}
                <span class="text-xs font-normal text-gray-400">/ {{ app.health?.chat_limit ?? app.health?.max_concurrent_chat ?? 1000 }}</span>
              </div>
            </div>
            <div class="rounded-xl bg-gray-50 p-2.5 dark:bg-dark-800/70">
              <div class="text-[11px] text-gray-500 dark:text-dark-400">平均首字 (TTFT)</div>
              <div class="mt-0.5 font-mono text-sm font-bold text-gray-900 dark:text-white">
                {{ ttftText }}
              </div>
            </div>
          </div>
        </div>
      </div>

      <!-- Row 3: Token Trend Chart + Model Live Stats -->
      <div class="grid grid-cols-1 gap-6 lg:grid-cols-3">
        <div class="card p-5 lg:col-span-2">
          <div class="mb-4 flex flex-wrap items-center justify-between gap-2">
            <div>
              <h3 class="text-sm font-semibold text-gray-900 dark:text-white">今日用量趋势</h3>
              <p class="text-xs text-gray-500 dark:text-dark-400">按小时统计请求数与 Token 消耗</p>
            </div>
            <button
              type="button"
              class="btn btn-secondary btn-sm"
              :disabled="loading || analyticsLoading"
              @click="loadAll(true)"
            >
              <RefreshCw class="h-3.5 w-3.5" :class="{ 'animate-spin': loading || analyticsLoading }" />
              刷新
            </button>
          </div>
          <div class="relative h-64">
            <canvas ref="chartCanvas" />
            <div
              v-if="chartEmpty"
              class="absolute inset-0 flex items-center justify-center text-sm text-gray-400"
            >
              {{ analyticsLoading ? '正在加载今日趋势...' : '今日暂无调用趋势数据' }}
            </div>
          </div>
        </div>

        <!-- 1h Live Model Health -->
        <div class="card p-5">
          <div class="mb-4 flex items-center justify-between">
            <div>
              <h3 class="text-sm font-semibold text-gray-900 dark:text-white">近 1h 模型实测</h3>
              <p class="text-xs text-gray-500 dark:text-dark-400">成功率与 p50 首字延迟</p>
            </div>
            <span class="badge badge-primary">{{ liveModels.length }} 模型</span>
          </div>
          <div v-if="!liveModels.length" class="py-12 text-center text-xs text-gray-400">
            近 1 小时暂无模型请求
          </div>
          <div v-else class="space-y-2.5">
            <div
              v-for="m in liveModels.slice(0, 7)"
              :key="m.id"
              class="flex items-center justify-between rounded-xl border border-gray-100 bg-gray-50/70 px-3 py-2.5 dark:border-dark-700/60 dark:bg-dark-800/50"
            >
              <div class="min-w-0 pr-2">
                <div class="truncate font-mono text-xs font-semibold text-gray-900 dark:text-white">
                  {{ m.id }}
                </div>
                <div class="text-[11px] text-gray-400">{{ m.requests }} 次请求</div>
              </div>
              <div class="flex shrink-0 items-center gap-2">
                <span class="font-mono text-xs text-gray-600 dark:text-gray-300">
                  {{ m.ttft_p50_ms != null ? `${(m.ttft_p50_ms / 1000).toFixed(2)}s` : '—' }}
                </span>
                <span
                  class="badge"
                  :class="
                    m.success_rate >= 95
                      ? 'bg-emerald-100 text-emerald-700 dark:bg-emerald-900/30 dark:text-emerald-300'
                      : m.success_rate >= 80
                        ? 'bg-amber-100 text-amber-700 dark:bg-amber-900/30 dark:text-amber-300'
                        : 'bg-red-100 text-red-700 dark:bg-red-900/30 dark:text-red-300'
                  "
                >
                  {{ m.success_rate.toFixed(0) }}%
                </span>
              </div>
            </div>
          </div>
        </div>
      </div>

      <!-- Row 4: Recent Requests Table -->
      <div class="card overflow-hidden">
        <div class="card-header flex items-center justify-between">
          <div>
            <h3 class="text-sm font-semibold text-gray-900 dark:text-white">最近请求记录</h3>
            <p class="text-xs text-gray-500 dark:text-dark-400">最新 12 条实时调用流水</p>
          </div>
          <button
            type="button"
            class="text-xs font-medium text-primary-600 hover:underline dark:text-primary-400"
            @click="router.push('/usage')"
          >
            查看全部用量 →
          </button>
        </div>
        <div class="overflow-x-auto">
          <table class="table">
            <thead>
              <tr>
                <th>时间</th>
                <th>模型</th>
                <th>账号</th>
                <th>出口</th>
                <th>状态</th>
                <th class="text-right">首字</th>
                <th class="text-right">耗时</th>
                <th class="text-right">Token</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="!recentRows.length">
                <td colspan="8" class="py-10 text-center text-gray-400">
                  {{ analyticsLoading ? '正在加载最近请求...' : '暂无请求记录' }}
                </td>
              </tr>
              <tr v-for="(r, idx) in recentRows" :key="idx">
                <td class="whitespace-nowrap font-mono text-xs">{{ fmtTimeShort(r.iso) }}</td>
                <td class="whitespace-nowrap font-mono text-xs font-medium text-gray-900 dark:text-white">
                  {{ r.model || '—' }}
                </td>
                <td class="whitespace-nowrap text-xs">{{ r.account_name || (r.account || '').slice(0, 8) || '—' }}</td>
                <td
                  class="whitespace-nowrap font-mono text-xs text-gray-500"
                  :title="r.proxy_exit || ''"
                >
                  {{ r.proxy_slot || r.proxy_exit || '直连' }}
                </td>
                <td>
                  <span
                    class="badge"
                    :class="
                      r.outcome === 'completed'
                        ? 'bg-emerald-100 text-emerald-700 dark:bg-emerald-900/30 dark:text-emerald-300'
                        : 'bg-red-100 text-red-700 dark:bg-red-900/30 dark:text-red-300'
                    "
                  >
                    {{ r.outcome === 'completed' ? '成功' : r.status || '失败' }}
                  </span>
                </td>
                <td class="whitespace-nowrap text-right font-mono text-xs">
                  {{ r.ttft_ms != null ? `${(r.ttft_ms / 1000).toFixed(2)}s` : '—' }}
                </td>
                <td class="whitespace-nowrap text-right font-mono text-xs">
                  {{ r.elapsed_ms != null ? `${(r.elapsed_ms / 1000).toFixed(2)}s` : '—' }}
                </td>
                <td class="whitespace-nowrap text-right font-mono text-xs font-medium">
                  {{ fmtCompact(r.total_tokens) }}
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>
    </div>
  </AppLayout>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { useRouter } from 'vue-router'
import { Chart, registerables } from 'chart.js'
import {
  Users,
  Zap,
  Activity,
  Coins,
  Sparkles,
  ArrowLeftRight,
  RefreshCw
} from 'lucide-vue-next'
import AppLayout from '@/components/layout/AppLayout.vue'
import { apiGet, apiPost, fmtCNY, fmtCompact, fmtTimeShort } from '@/api/client'
import { countAccountStatuses } from '@/utils/accountStatus'
import { useAppStore } from '@/stores/app'

Chart.register(...registerables)

const router = useRouter()
const app = useAppStore()

const loading = ref(false)
const analyticsLoading = ref(false)
const checkinBusy = ref(false)
const realmBusy = ref(false)
const accounts = ref<any[]>(app.cachedAccounts)
const proxyCount = ref(app.cachedProxySlots.filter((s: any) => s.enabled !== false).length)
const todaySummary = ref<any>(null)
const allTimeSummary = ref<any>(null)
const usdCny = ref<number>(7.25)
const liveModels = ref<any[]>([])
const recentRows = ref<any[]>([])
const chartCanvas = ref<HTMLCanvasElement | null>(null)
const chartEmpty = ref(true)
let chartInst: Chart | null = null
let pollTimer: number | null = null

const todayPrefix = () => {
  const d = new Date()
  const p = (n: number) => String(n).padStart(2, '0')
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())}`
}

const totalCapacity = computed(() => {
  const fromHealth = app.health?.total_capacity_current_realm ?? app.health?.total_capacity
  if (fromHealth != null) return Number(fromHealth)
  let sum = 0
  for (const a of accounts.value) {
    if (a.ready && (!app.activeRealm || a.realm === app.activeRealm)) {
      sum += Number(a.maxConcurrency || 10)
    }
  }
  return sum
})

const stats = computed(() => {
  const today = todayPrefix()
  const list = accounts.value.filter((a) => !app.activeRealm || a.realm === app.activeRealm)
  const c = countAccountStatuses(list)
  let enabled = 0
  let checkedToday = 0
  let availCredits = 0
  for (const a of list) {
    if (a.enabled) enabled++
    if (a.ready) {
      const rem = Number(a.credits?.remain || 0)
      if (Number.isFinite(rem) && rem > 0) availCredits += rem
    }
    if (String(a.lastCheckin || '').startsWith(today)) checkedToday++
  }
  const coolParts: string[] = []
  if (c.balance > 0) coolParts.push(`额度冷却 ${c.balance}`)
  if (c.cooldown > 0) coolParts.push(`限流冷却 ${c.cooldown}`)
  if (c.restricted > 0) coolParts.push(`403冷却 ${c.restricted}`)
  if (c.breaker > 0) coolParts.push(`熔断冷却 ${c.breaker}`)
  return {
    total: c.total,
    enabled,
    ready: c.ready,
    restricted: c.restricted,
    coolingTotal: c.coolingTotal,
    coolingTooltip: coolParts.join(' · '),
    revoked: c.revoked,
    disabled: c.disabled,
    other: c.other,
    checkedToday,
    availCredits,
    readyPct: c.total ? Math.round((c.ready / c.total) * 100) : 0,
    checkedPct: enabled ? Math.round((checkedToday / enabled) * 100) : 0
  }
})

const successRateText = computed(() => {
  const ok = Number(todaySummary.value?.requests || 0)
  const err = Number(todaySummary.value?.errors || 0)
  const tot = ok + err
  if (!tot) return '—'
  return ((ok / tot) * 100).toFixed(1) + '%'
})

const cacheHitText = computed(() => {
  const v = todaySummary.value?.cache_hit_pct
  return v != null ? `${Number(v).toFixed(1)}%` : '—'
})

const ttftText = computed(() => {
  const v = todaySummary.value?.ttft_ms_avg
  if (v == null || v <= 0) return '—'
  return v >= 1000 ? `${(v / 1000).toFixed(2)}s` : `${Math.round(v)}ms`
})

function formatExactCNYWithUSD(cnyVal: number): string {
  const cny = Number(cnyVal || 0)
  const rate = usdCny.value > 0 ? usdCny.value : 7.25
  const usd = cny / rate
  return `¥${cny.toLocaleString('zh-CN', { minimumFractionDigits: 2, maximumFractionDigits: 2 })} (≈ $${usd.toLocaleString('en-US', { minimumFractionDigits: 2, maximumFractionDigits: 2 })})`
}

const todayCostTooltip = computed(
  () => `今日估算价值：${formatExactCNYWithUSD(todaySummary.value?.cost_cny ?? 0)}`
)

const allTimeCostTooltip = computed(
  () => `累计估算价值：${formatExactCNYWithUSD(allTimeSummary.value?.cost_cny ?? 0)}`
)

const creditsTooltip = computed(() => {
  const used = Number(todaySummary.value?.credit || 0)
  return `池内可用积分：${Math.round(stats.value.availCredits).toLocaleString()} · 今日消耗积分：${used.toFixed(1)}`
})

const tokenValueTooltip = computed(
  () => `${todayCostTooltip.value} | ${allTimeCostTooltip.value} | ${creditsTooltip.value}`
)

function drawTrendChart(points: any[]) {
  if (!chartCanvas.value) return
  if (chartInst) {
    chartInst.destroy()
    chartInst = null
  }
  if (!points || !points.length) {
    chartEmpty.value = true
    return
  }
  chartEmpty.value = false
  const isDark = document.documentElement.classList.contains('dark')
  const labels = points.map((p) => String(p.label || p.iso || '').slice(-5))
  const tokens = points.map((p) => Number(p.total_tokens || 0))
  const reqs = points.map((p) => Number(p.requests || 0))

  chartInst = new Chart(chartCanvas.value, {
    type: 'bar',
    data: {
      labels,
      datasets: [
        {
          label: 'Token 消耗',
          data: tokens,
          backgroundColor: isDark ? 'rgba(20, 184, 166, 0.55)' : 'rgba(20, 184, 166, 0.72)',
          borderRadius: 6,
          maxBarThickness: 28,
          yAxisID: 'y'
        },
        {
          label: '请求数',
          type: 'line',
          data: reqs,
          borderColor: '#6366f1',
          backgroundColor: 'rgba(99, 102, 241, 0.12)',
          tension: 0.35,
          pointRadius: 2.5,
          yAxisID: 'y1'
        }
      ]
    },
    options: {
      responsive: true,
      maintainAspectRatio: false,
      interaction: { mode: 'index', intersect: false },
      plugins: {
        legend: {
          position: 'bottom',
          labels: { color: isDark ? '#94a3b8' : '#64748b', boxWidth: 10, font: { size: 11 } }
        }
      },
      scales: {
        x: {
          grid: { display: false },
          ticks: { color: isDark ? '#94a3b8' : '#64748b', font: { size: 11 } }
        },
        y: {
          position: 'left',
          grid: { color: isDark ? 'rgba(51,65,85,0.4)' : 'rgba(226,232,240,0.8)' },
          ticks: {
            color: isDark ? '#94a3b8' : '#64748b',
            font: { size: 11 },
            callback: (v) => fmtCompact(Number(v))
          }
        },
        y1: {
          position: 'right',
          grid: { drawOnChartArea: false },
          ticks: { color: isDark ? '#94a3b8' : '#64748b', font: { size: 11 } }
        }
      }
    }
  })
}

async function loadAll(manual = false) {
  loading.value = true
  const t0 = Date.now()
  try {
    await app.refreshHealth()
    const [acctList, slotList] = await Promise.all([
      app.fetchAccounts(manual).catch(() => app.cachedAccounts),
      app.fetchProxySlots(manual).catch(() => app.cachedProxySlots)
    ])
    accounts.value = acctList || []
    proxyCount.value = (slotList || []).filter((s: any) => s.enabled !== false).length
    // Warm settings/scheduler in background for instant first-click into Settings
    app.warmCoreCaches()
  } finally {
    if (manual) {
      const elapsed = Date.now() - t0
      if (elapsed < 420) await new Promise((r) => setTimeout(r, 420 - elapsed))
    }
    loading.value = false
  }

  // Load heavier usage endpoints independently so accounts & KPIs never wait on cold scan
  analyticsLoading.value = true
  const realm = app.activeRealm || 'cn'
  try {
    const [anRes, tsRes, recRes, liveRes] = await Promise.all([
      apiGet(`/usage/analytics?realm=${realm}&range=today`, 30000).catch(() => null),
      apiGet(`/usage/timeseries?realm=${realm}&range=today`, 30000).catch(() => null),
      apiGet(`/usage/recent?realm=${realm}&page=1&limit=12`, 30000).catch(() => null),
      apiGet(`/usage/model-live?realm=${realm}&window=3600`, 30000).catch(() => null)
    ])
    if (anRes?.summary) {
      todaySummary.value = anRes.summary.window || null
      allTimeSummary.value = anRes.summary.all_time || null
    }
    if (anRes?.usd_cny != null && Number(anRes.usd_cny) > 0) {
      usdCny.value = Number(anRes.usd_cny)
    }
    if (recRes?.rows) recentRows.value = recRes.rows
    if (liveRes?.models) {
      liveModels.value = Object.entries(liveRes.models)
        .map(([id, v]: [string, any]) => ({ id, ...v }))
        .sort((a, b) => (b.requests || 0) - (a.requests || 0))
    }
    const pts = tsRes?.points || tsRes?.series || []
    drawTrendChart(pts)
    if (manual) app.toast('success', '仪表盘数据已刷新')
  } finally {
    analyticsLoading.value = false
  }
}

async function quickCheckin() {
  checkinBusy.value = true
  try {
    const r = await apiPost('/accounts/checkin', {}, 90000)
    const s = r?.summary
    if (s) {
      app.toast(
        'success',
        '加油站签到完成',
        `新签 ${s.checked || 0} 个 · 已签跳过 ${s.skipped_today || 0} 个 · 失败 ${s.failed || 0} 个`
      )
    } else {
      app.toast('success', '签到完成')
    }
    await loadAll()
  } catch (e: any) {
    app.toast('error', '签到失败', e?.message)
  } finally {
    checkinBusy.value = false
  }
}

async function toggleRealm() {
  realmBusy.value = true
  const next = app.activeRealm === 'cn' ? 'intl' : 'cn'
  try {
    await apiPost('/realm', { realm: next })
    app.activeRealm = next
    app.toast('success', `已切换默认出口为 ${next === 'cn' ? '国内版 CN' : '国际版 Intl'}`)
    await loadAll()
  } catch (e: any) {
    app.toast('error', '切换失败', e?.message)
  } finally {
    realmBusy.value = false
  }
}

let pollTick = 0
async function silentSyncDashboard() {
  if (document.hidden) return
  await app.refreshHealth()
  pollTick++
  if (pollTick % 3 === 0) {
    try {
      const realm = app.activeRealm || 'cn'
      const [acctList, anRes] = await Promise.all([
        app.fetchAccounts(true).catch(() => null),
        apiGet(`/usage/analytics?realm=${realm}&range=today`, 15000).catch(() => null)
      ])
      if (Array.isArray(acctList)) accounts.value = acctList
      if (anRes?.summary) {
        todaySummary.value = anRes.summary.window || null
        allTimeSummary.value = anRes.summary.all_time || null
      }
    } catch {}
  }
}

onMounted(() => {
  loadAll()
  pollTimer = window.setInterval(silentSyncDashboard, 6000)
})

onBeforeUnmount(() => {
  if (pollTimer) clearInterval(pollTimer)
  if (chartInst) chartInst.destroy()
})
</script>
