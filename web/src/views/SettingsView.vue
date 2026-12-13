<template>
  <AppLayout>
    <div class="grid grid-cols-1 gap-6 lg:grid-cols-2">
      <!-- Card 1: API Keys for Downstream (Sub2API / NewAPI / Clients) -->
      <div class="card p-6 lg:col-span-2">
        <div class="mb-4 flex flex-wrap items-center justify-between gap-2">
          <div>
            <h3 class="text-base font-semibold text-gray-900 dark:text-white">网关 API Keys</h3>
            <p class="text-xs text-gray-500 dark:text-dark-400">
              供下游 Sub2API / NewAPI / OpenAI 客户端接入的访问密钥
            </p>
          </div>
          <div class="flex gap-2">
            <button type="button" class="btn btn-secondary btn-sm" @click="addKeyRow">
              <Plus class="h-4 w-4" /> 添加 Key
            </button>
            <button type="button" class="btn btn-primary btn-sm" :disabled="savingKeys" @click="saveKeys">
              <Save class="h-4 w-4" /> {{ savingKeys ? '保存中...' : '保存 Keys' }}
            </button>
          </div>
        </div>

        <div class="space-y-3">
          <div
            v-for="(k, idx) in apiKeys"
            :key="k.id || idx"
            class="grid grid-cols-1 gap-2 rounded-xl border border-gray-200 bg-gray-50/70 p-3 dark:border-dark-700 dark:bg-dark-800/50 md:grid-cols-12 md:items-center"
          >
            <input v-model="k.name" type="text" class="input py-1.5 text-xs md:col-span-2" placeholder="名称" />
            <input
              v-model="k.key"
              type="text"
              class="input py-1.5 font-mono text-xs md:col-span-5"
              :placeholder="k.masked ? `当前: ${k.masked}（留空保持原密钥）` : 'sk-...（留空保持原密钥）'"
            />
            <div class="md:col-span-2">
              <BaseSelect
                v-model="k.realm"
                :options="[
                  { value: 'all', label: '跟随默认' },
                  { value: 'cn', label: '国内版 CN' },
                  { value: 'intl', label: '国际版 Intl' }
                ]"
                :searchable="false"
                size="sm"
              />
            </div>
            <label class="flex items-center gap-1.5 text-xs text-gray-600 dark:text-gray-300 md:col-span-2">
              <input v-model="k.enabled" type="checkbox" class="rounded text-primary-600" />
              启用
            </label>
            <div class="text-right md:col-span-1">
              <button
                type="button"
                class="rounded-lg border border-red-200 px-2 py-1 text-xs text-red-600 hover:bg-red-50 dark:border-red-900/50 dark:text-red-400"
                @click="apiKeys.splice(idx, 1)"
              >
                删
              </button>
            </div>
          </div>
        </div>
      </div>

      <!-- Card 2: Concurrency & Anti-Risk Tuning -->
      <div class="card p-6">
        <h3 class="mb-1 text-base font-semibold text-gray-900 dark:text-white">并发与防风控配置</h3>
        <p class="mb-4 text-xs text-gray-500 dark:text-dark-400">
          每个 WB 账号默认容量为 <b>10</b>（可在账号「编辑」弹窗中单独调整）；此处填 <b>0</b> 表示完全按各账号自身容量生效，填正整数则作为全局单号硬顶上限。
        </p>
        <div class="space-y-4">
          <div class="grid grid-cols-2 gap-3 rounded-xl bg-gray-50 p-3 text-xs dark:bg-dark-800/70">
            <div>
              <div class="text-gray-400">单号默认容量</div>
              <div class="mt-0.5 font-mono text-sm font-bold text-primary-600 dark:text-primary-400">
                {{ app.health?.default_account_capacity ?? 10 }}
              </div>
            </div>
            <div>
              <div class="text-gray-400">当前池总容量</div>
              <div class="mt-0.5 font-mono text-sm font-bold text-gray-900 dark:text-white">
                {{ app.health?.total_capacity_current_realm ?? app.health?.total_capacity ?? 0 }}
                <span class="font-normal text-gray-400">({{ app.health?.accounts_ready_current_realm ?? 0 }} 号可调度)</span>
              </div>
            </div>
          </div>
          <div>
            <label class="input-label">全局单号并发硬顶（0 = 按各账号自身容量生效）</label>
            <input
              v-model.number="accountMaxConcurrent"
              type="number"
              min="0"
              max="200"
              class="input text-sm"
              placeholder="0（按各账号容量，默认 10）"
            />
          </div>
          <label class="flex cursor-pointer items-center gap-2 text-sm text-gray-700 dark:text-gray-300">
            <input v-model="egressBackoff" type="checkbox" class="rounded text-primary-600" />
            启用出口级瞬断退避
          </label>
          <div class="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <div>
              <label class="input-label">全局保留积分（0 = 不留底）</label>
              <input
                v-model.number="reserveCredits"
                type="number"
                min="0"
                max="1000000"
                class="input text-sm"
                placeholder="0"
              />
            </div>
            <div>
              <label class="input-label">视觉图片兼容转码策略</label>
              <BaseSelect
                v-model="imageFormatPolicy"
                :options="[
                  { value: 'auto', label: '自动转码（推荐）' },
                  { value: 'png', label: '强制转为 PNG' },
                  { value: 'jpeg', label: '强制转为 JPEG' },
                  { value: 'off', label: '关闭（原样透传）' }
                ]"
                :searchable="false"
              />
            </div>
          </div>
          <p class="text-[11px] text-gray-400">
            自动将 BMP / TIFF / SVG / AVIF / HEIC / JP2 / ICO / TGA 转为上游支持的 PNG 或 JPEG（单图上限 32MB / 40MP）。
          </p>
          <label class="flex cursor-pointer items-center gap-2 text-sm text-gray-700 dark:text-gray-300">
            <input v-model="enableAnthropicMessages" type="checkbox" class="rounded text-primary-600" />
            启用 Anthropic Messages 协议接口（<code class="font-mono text-xs">/v1/messages</code> &amp; <code class="font-mono text-xs">/anthropic/v1/messages</code>）
          </label>
          <button type="button" class="btn btn-primary btn-sm" :disabled="savingPerf" @click="savePerfSettings">
            <Save class="h-4 w-4" /> {{ savingPerf ? '保存中...' : '保存配置' }}
          </button>
        </div>
      </div>

      <!-- Card 3: Panel Password -->
      <div class="card p-6">
        <h3 class="mb-1 text-base font-semibold text-gray-900 dark:text-white">面板访问密码</h3>
        <p class="mb-4 text-xs text-gray-500 dark:text-dark-400">修改登录控制台的管理员密码</p>
        <div class="space-y-3">
          <div>
            <label class="input-label">当前密码</label>
            <input v-model="pwdCurrent" type="password" class="input text-sm" placeholder="当前密码" />
          </div>
          <div>
            <label class="input-label">新密码（至少 4 位）</label>
            <input v-model="pwdNext" type="password" class="input text-sm" placeholder="新密码" />
          </div>
          <button type="button" class="btn btn-primary btn-sm" :disabled="savingPwd" @click="changePassword">
            修改密码
          </button>
        </div>
      </div>

      <!-- Card 4: Background Scheduler Control -->
      <div class="card p-6">
        <div class="mb-3 flex items-center justify-between">
          <div>
            <h3 class="text-base font-semibold text-gray-900 dark:text-white">后台定时调度器</h3>
            <p class="text-xs text-gray-500 dark:text-dark-400">
              09:00 / 21:00 自动签到与猫猫旅行 · 22:00 凭证保活
            </p>
          </div>
          <span
            class="badge"
            :class="
              sched?.enabled
                ? 'bg-emerald-100 text-emerald-700 dark:bg-emerald-900/30 dark:text-emerald-300'
                : 'bg-gray-100 text-gray-500 dark:bg-dark-700 dark:text-dark-300'
            "
          >
            {{ sched?.enabled ? '运行中' : '已暂停' }}
          </span>
        </div>
        <div class="mb-3 space-y-1 text-xs text-gray-600 dark:text-gray-300">
          <div>上次巡检：{{ sched?.last_run || '—' }}</div>
          <div>下次计划：{{ sched?.next_run || '—' }}</div>
          <div>
            额度自动刷新：
            <span class="font-medium text-emerald-600 dark:text-emerald-400">{{ creditsAutoSummary }}</span>
            <span v-if="sched?.credits_refresher?.last_run" class="ml-1.5 text-gray-400">
              (上次 {{ sched.credits_refresher.last_run }})
            </span>
          </div>
        </div>

        <!-- Auto Credits Refresh Controls -->
        <div class="mb-3 space-y-2.5 rounded-xl border border-emerald-200/70 bg-emerald-50/40 p-3 dark:border-emerald-900/40 dark:bg-emerald-950/20">
          <div class="flex flex-wrap items-center justify-between gap-2">
            <label class="text-xs font-semibold text-gray-800 dark:text-gray-200">
              额度定时自动刷新间隔（分钟，0=关闭）
            </label>
            <div class="flex flex-wrap gap-1">
              <button
                v-for="m in [3, 5, 10, 30, 0]"
                :key="m"
                type="button"
                class="rounded-md px-2 py-0.5 text-[11px] font-medium transition"
                :class="
                  Number(creditsRefreshMinutes) === m
                    ? 'bg-emerald-600 text-white'
                    : 'bg-white text-gray-600 ring-1 ring-gray-200 hover:bg-gray-50 dark:bg-dark-800 dark:text-gray-300 dark:ring-dark-600'
                "
                @click="creditsRefreshMinutes = m"
              >
                {{ m === 0 ? '关闭' : `${m}分` }}
              </button>
            </div>
          </div>
          <div class="flex items-center gap-2">
            <input
              v-model.number="creditsRefreshMinutes"
              type="number"
              min="0"
              max="43200"
              step="1"
              class="input w-28 py-1 text-xs"
              placeholder="5"
            />
            <span class="text-[11px] text-gray-500 dark:text-dark-400">
              后台每 30s 错峰巡检过期账号（每轮最多 10 号，防风控）
            </span>
          </div>
          <label class="flex cursor-pointer items-center gap-2 text-xs text-gray-700 dark:text-gray-300">
            <input v-model="creditsRefreshAfterChat" type="checkbox" class="rounded text-emerald-600" />
            对话完成后自动同步该号最新额度（3s 结算等待 + 60s 单号防抖）
          </label>
        </div>

        <div class="mb-4 grid grid-cols-3 gap-2 rounded-xl bg-gray-50 p-3 dark:bg-dark-800/70">
          <div>
            <label class="block text-[11px] text-gray-500">签到最小延时(秒)</label>
            <input v-model.number="checkinDelayMin" type="number" min="0" max="60" step="0.5" class="input mt-1 py-1 text-xs" />
          </div>
          <div>
            <label class="block text-[11px] text-gray-500">签到最大延时(秒)</label>
            <input v-model.number="checkinDelayMax" type="number" min="0" max="60" step="0.5" class="input mt-1 py-1 text-xs" />
          </div>
          <div>
            <label class="block text-[11px] text-gray-500">整点随机错峰(分)</label>
            <input v-model.number="checkinJitterMinutes" type="number" min="0" max="55" class="input mt-1 py-1 text-xs" />
          </div>
        </div>
        <div class="flex flex-wrap gap-2">
          <button type="button" class="btn btn-secondary btn-sm" @click="toggleScheduler">
            {{ sched?.enabled ? '暂停调度器' : '恢复调度器' }}
          </button>
          <button type="button" class="btn btn-secondary btn-sm" @click="triggerScheduler">
            立即巡检一次
          </button>
          <button type="button" class="btn btn-primary btn-sm" :disabled="savingCheckin" @click="saveCheckinTiming">
            <Save class="h-3.5 w-3.5" /> {{ savingCheckin ? '保存中...' : '保存调度与额度刷新' }}
          </button>
        </div>
      </div>

      <!-- Card 5: Runtime Info -->
      <div class="card p-6">
        <h3 class="mb-3 text-base font-semibold text-gray-900 dark:text-white">Go 引擎运行信息</h3>
        <dl class="space-y-2 text-xs">
          <div class="flex justify-between border-b border-gray-100 pb-2 dark:border-dark-700">
            <dt class="text-gray-500">转发引擎</dt>
            <dd class="font-mono font-semibold text-gray-900 dark:text-white">
              {{ app.health?.engine || 'wb-gateway-go' }} (Pure Go)
            </dd>
          </div>
          <div class="flex justify-between border-b border-gray-100 pb-2 dark:border-dark-700">
            <dt class="text-gray-500">出站 TLS 指纹</dt>
            <dd class="font-mono font-semibold text-primary-600 dark:text-primary-400">
              {{ app.health?.tls_profile === 'golang' ? 'Go crypto/tls' : `uTLS (${app.health?.tls_profile || 'chrome'})` }}
            </dd>
          </div>
          <div class="flex justify-between border-b border-gray-100 pb-2 dark:border-dark-700">
            <dt class="text-gray-500">403 风控策略</dt>
            <dd class="font-medium text-gray-800 dark:text-gray-200">单号冷却 24h · 不连坐其他号</dd>
          </div>
          <div class="flex justify-between border-b border-gray-100 pb-2 dark:border-dark-700">
            <dt class="text-gray-500">12153 失效号策略</dt>
            <dd class="font-medium text-gray-800 dark:text-gray-200">自动写盘隔离 · 重启不复活</dd>
          </div>
          <div class="flex justify-between border-b border-gray-100 pb-2 dark:border-dark-700">
            <dt class="text-gray-500">视觉转码策略</dt>
            <dd class="font-mono font-medium text-primary-600 dark:text-primary-400">
              {{ app.health?.image_format_policy || imageFormatPolicy }}
            </dd>
          </div>
          <div class="flex justify-between">
            <dt class="text-gray-500">实时吞吐 (60s)</dt>
            <dd class="font-mono font-medium text-gray-800 dark:text-gray-200">
              RPM {{ app.health?.rpm ?? 0 }} · TPM {{ app.health?.tpm ?? 0 }}
            </dd>
          </div>
        </dl>
      </div>

      <!-- Card 6: Per-Model Reasoning Effort Rules (v2.5.1) -->
      <div class="card p-6 lg:col-span-2">
        <div class="mb-4 flex flex-wrap items-center justify-between gap-2">
          <div>
            <h3 class="text-base font-semibold text-gray-900 dark:text-white">按模型思考强度规则</h3>
            <p class="text-xs text-gray-500 dark:text-dark-400">
              为指定模型配置默认 <code class="font-mono">reasoning_effort</code>，勾选「强制覆盖」将无视客户端参数（未配置的模型原样透传）。
            </p>
          </div>
          <div class="flex gap-2">
            <button type="button" class="btn btn-secondary btn-sm" @click="addEffortRow">
              <Plus class="h-4 w-4" /> 添加规则
            </button>
            <button type="button" class="btn btn-primary btn-sm" :disabled="savingEfforts" @click="saveEffortRules">
              <Save class="h-4 w-4" /> {{ savingEfforts ? '保存中...' : '保存规则' }}
            </button>
          </div>
        </div>
        <div v-if="!effortRows.length" class="rounded-xl border border-dashed border-gray-200 py-5 text-center text-xs text-gray-400 dark:border-dark-700">
          暂未配置按模型思考强度规则，点击「添加规则」即可生效
        </div>
        <div v-else class="space-y-2.5">
          <div
            v-for="(row, idx) in effortRows"
            :key="idx"
            class="grid grid-cols-1 gap-2 rounded-xl border border-gray-200 bg-gray-50/70 p-3 dark:border-dark-700 dark:bg-dark-800/50 md:grid-cols-12 md:items-center"
          >
            <input
              v-model="row.model"
              type="text"
              class="input py-1.5 font-mono text-xs md:col-span-5"
              placeholder="模型 ID，例如 deepseek-v4.1-flash 或 glm-5.1"
            />
            <div class="md:col-span-3">
              <BaseSelect
                v-model="row.effort"
                :options="effortOptions"
                :searchable="false"
                size="sm"
              />
            </div>
            <label class="flex cursor-pointer items-center gap-1.5 text-xs text-gray-600 dark:text-gray-300 md:col-span-3">
              <input v-model="row.force" type="checkbox" class="rounded text-primary-600" />
              强制覆盖客户端参数
            </label>
            <div class="text-right md:col-span-1">
              <button
                type="button"
                class="rounded-lg border border-red-200 px-2 py-1 text-xs text-red-600 hover:bg-red-50 dark:border-red-900/50 dark:text-red-400"
                @click="effortRows.splice(idx, 1)"
              >
                删
              </button>
            </div>
          </div>
        </div>
      </div>
    </div>
  </AppLayout>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { Plus, Save } from 'lucide-vue-next'
import AppLayout from '@/components/layout/AppLayout.vue'
import BaseSelect from '@/components/common/BaseSelect.vue'
import { apiGet, apiPost } from '@/api/client'
import { useAppStore } from '@/stores/app'

const app = useAppStore()
const apiKeys = ref<any[]>(
  (app.cachedSettings?.api_keys || []).map((k: any) => ({
    id: k.id || '',
    name: k.name || '',
    key: '',
    masked: k.masked || k.key_masked || '',
    realm: k.realm || 'all',
    enabled: k.enabled !== false
  }))
)
const accountMaxConcurrent = ref(Number(app.cachedSettings?.account_max_concurrent || 0))
const egressBackoff = ref(Boolean(app.cachedSettings?.egress_backoff_enabled))
const enableAnthropicMessages = ref(Boolean(app.cachedSettings?.enable_anthropic_messages))
const reserveCredits = ref(Number(app.cachedSettings?.reserve_credits || 0))
const imageFormatPolicy = ref(String(app.cachedSettings?.image_format_policy || 'auto'))
const creditsRefreshMinutes = ref(Number(app.cachedSettings?.credits_refresh_minutes ?? 5))
const creditsRefreshAfterChat = ref(app.cachedSettings?.credits_refresh_after_chat !== false)
const checkinDelayMin = ref(Number(app.cachedSettings?.checkin_delay_min ?? 3))
const checkinDelayMax = ref(Number(app.cachedSettings?.checkin_delay_max ?? 8))
const checkinJitterMinutes = ref(Number(app.cachedSettings?.checkin_jitter_minutes ?? 0))
const creditsAutoSummary = computed(() => {
  const m = Number(creditsRefreshMinutes.value || 0)
  const parts: string[] = []
  if (m > 0) parts.push(`每 ${m} 分钟`)
  if (creditsRefreshAfterChat.value) parts.push('对话后自动同步')
  return parts.length ? parts.join(' + ') : '已关闭（仅手动）'
})
const effortOptions = [
  { value: 'none', label: 'none (关闭思考)' },
  { value: 'minimal', label: 'minimal' },
  { value: 'low', label: 'low' },
  { value: 'medium', label: 'medium' },
  { value: 'high', label: 'high' },
  { value: 'xhigh', label: 'xhigh' },
  { value: 'max', label: 'max' }
]
const effortRows = ref<Array<{ model: string; effort: string; force: boolean }>>([])
const sched = ref<any>(app.cachedScheduler || null)
const savingKeys = ref(false)
const savingPerf = ref(false)
const savingCheckin = ref(false)
const savingEfforts = ref(false)
const savingPwd = ref(false)
const pwdCurrent = ref('')
const pwdNext = ref('')

async function loadAll() {
  try {
    const [st, sc] = await Promise.all([
      apiGet('/settings', 12000),
      apiGet('/scheduler', 12000).catch(() => null)
    ])
    apiKeys.value = (st?.api_keys || []).map((k: any) => ({
      id: k.id || '',
      name: k.name || '',
      key: '',
      masked: k.masked || k.key_masked || '',
      realm: k.realm || 'all',
      enabled: k.enabled !== false
    }))
    app.cachedSettings = st
    app.cachedScheduler = sc
    accountMaxConcurrent.value = Number(st?.account_max_concurrent || 0)
    egressBackoff.value = Boolean(st?.egress_backoff_enabled)
    enableAnthropicMessages.value = Boolean(st?.enable_anthropic_messages)
    reserveCredits.value = Number(st?.reserve_credits || 0)
    imageFormatPolicy.value = String(st?.image_format_policy || 'auto')
    creditsRefreshMinutes.value = Number(st?.credits_refresh_minutes ?? 5)
    creditsRefreshAfterChat.value = st?.credits_refresh_after_chat !== false
    checkinDelayMin.value = Number(st?.checkin_delay_min ?? 3)
    checkinDelayMax.value = Number(st?.checkin_delay_max ?? 8)
    checkinJitterMinutes.value = Number(st?.checkin_jitter_minutes ?? 0)
    const mre = st?.model_reasoning_efforts || {}
    effortRows.value = Object.entries(mre).map(([model, rule]: [string, any]) => ({
      model,
      effort: typeof rule === 'string' ? rule : String(rule?.effort || 'high'),
      force: Boolean(typeof rule === 'object' && rule?.force)
    }))
    sched.value = sc
  } catch (e: any) {
    app.toast('error', '读取设置失败', e?.message)
  }
}

function addKeyRow() {
  const rand = Math.random().toString(36).slice(2, 10) + Math.random().toString(36).slice(2, 10)
  apiKeys.value.push({
    id: '',
    name: `key-${apiKeys.value.length + 1}`,
    key: `sk-wb-${rand}`,
    realm: 'cn',
    enabled: true
  })
}

async function saveKeys() {
  savingKeys.value = true
  try {
    const payloadKeys = apiKeys.value.map((k: any) => {
      const row: Record<string, any> = {
        id: k.id || '',
        name: k.name || '',
        realm: k.realm === 'all' ? '' : (k.realm || ''),
        enabled: k.enabled !== false
      }
      if (String(k.key || '').trim()) row.key = String(k.key).trim()
      return row
    })
    await apiPost('/settings/save', { api_keys: payloadKeys })
    app.toast('success', 'API Keys 已保存')
    await loadAll()
  } catch (e: any) {
    app.toast('error', '保存失败', e?.message)
  } finally {
    savingKeys.value = false
  }
}

async function savePerfSettings() {
  savingPerf.value = true
  try {
    await apiPost('/settings/save', {
      account_max_concurrent: Math.max(0, Math.min(200, Number(accountMaxConcurrent.value || 0))),
      egress_backoff_enabled: Boolean(egressBackoff.value),
      enable_anthropic_messages: Boolean(enableAnthropicMessages.value),
      reserve_credits: Math.max(0, Math.min(1000000, Math.floor(Number(reserveCredits.value || 0)))),
      image_format_policy: imageFormatPolicy.value || 'auto'
    })
    await Promise.all([loadAll(), app.refreshHealth()])
    app.toast('success', '并发与防风控配置已保存')
  } catch (e: any) {
    app.toast('error', '保存失败', e?.message)
  } finally {
    savingPerf.value = false
  }
}

async function changePassword() {
  if (!pwdCurrent.value || pwdNext.value.length < 4) {
    app.toast('warning', '请输入当前密码与至少 4 位新密码')
    return
  }
  savingPwd.value = true
  try {
    await apiPost('/panel/password', {
      current_password: pwdCurrent.value,
      new_password: pwdNext.value
    })
    pwdCurrent.value = ''
    pwdNext.value = ''
    app.defaultPassword = false
    app.toast('success', '面板密码已修改')
  } catch (e: any) {
    app.toast('error', '修改密码失败', e?.message)
  } finally {
    savingPwd.value = false
  }
}

async function toggleScheduler() {
  try {
    const r = await apiPost('/scheduler/toggle', { enabled: !sched.value?.enabled })
    sched.value = { ...(sched.value || {}), enabled: r.enabled }
    app.toast('success', r.enabled ? '调度器已恢复运行' : '调度器已暂停')
  } catch (e: any) {
    app.toast('error', '切换失败', e?.message)
  }
}

async function triggerScheduler() {
  try {
    await apiPost('/scheduler/trigger', {})
    app.toast('success', '已触发后台巡检')
  } catch (e: any) {
    app.toast('error', '触发失败', e?.message)
  }
}

async function saveCheckinTiming() {
  savingCheckin.value = true
  try {
    const minD = Math.max(0, Math.min(60, Number(checkinDelayMin.value || 0)))
    const maxD = Math.max(minD, Math.min(60, Number(checkinDelayMax.value || 0)))
    const jitter = Math.max(0, Math.min(55, Math.floor(Number(checkinJitterMinutes.value || 0))))
    const credMins = Math.max(0, Math.min(43200, Number(creditsRefreshMinutes.value || 0)))
    await apiPost('/settings/save', {
      credits_refresh_minutes: credMins,
      credits_refresh_after_chat: Boolean(creditsRefreshAfterChat.value),
      checkin_delay_min: minD,
      checkin_delay_max: maxD,
      checkin_jitter_minutes: jitter
    })
    await Promise.all([loadAll(), app.refreshHealth()])
    app.toast('success', '调度与额度自动刷新配置已保存')
  } catch (e: any) {
    app.toast('error', '保存失败', e?.message)
  } finally {
    savingCheckin.value = false
  }
}

function addEffortRow() {
  effortRows.value.push({ model: '', effort: 'high', force: false })
}

async function saveEffortRules() {
  savingEfforts.value = true
  try {
    const map: Record<string, { effort: string; force: boolean }> = {}
    for (const r of effortRows.value) {
      const m = String(r.model || '').trim()
      if (!m) continue
      map[m] = { effort: r.effort || 'high', force: Boolean(r.force) }
    }
    await apiPost('/settings/save', { model_reasoning_efforts: map })
    await loadAll()
    app.toast('success', '按模型思考强度规则已保存')
  } catch (e: any) {
    app.toast('error', '保存失败', e?.message)
  } finally {
    savingEfforts.value = false
  }
}

onMounted(loadAll)
</script>
