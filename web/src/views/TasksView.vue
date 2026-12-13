<template>
  <AppLayout>
    <div class="space-y-6">
      <!-- Top Account Selector & Quick Actions Bar -->
      <div class="flex flex-wrap items-center justify-between gap-3">
        <div class="flex flex-wrap items-center gap-2.5">
          <div class="w-60">
            <BaseSelect
              v-model="selectedUid"
              :options="accountOptions"
              :searchable="true"
              placeholder="选择查看账号..."
              @change="loadTasks(true)"
            />
          </div>
          <button
            type="button"
            class="btn btn-secondary px-3 py-2 text-sm"
            :disabled="loading"
            @click="loadTasks(true)"
          >
            <RefreshCw class="h-4 w-4" :class="{ 'animate-spin': loading }" />
            <span>刷新</span>
          </button>
        </div>

        <div class="flex flex-wrap items-center gap-2">
          <button
            type="button"
            class="btn btn-secondary btn-sm"
            :disabled="busy !== ''"
            @click="runCheckin"
          >
            <Sparkles class="h-4 w-4 text-amber-500" />
            {{ busy === 'checkin' ? '签到中...' : 'Buddy 加油站签到' }}
          </button>
          <button
            type="button"
            class="btn btn-secondary btn-sm"
            :disabled="busy !== ''"
            @click="runCatTravel"
          >
            <Cat class="h-4 w-4 text-primary-500" />
            {{ busy === 'travel' ? '处理中...' : '猫猫旅行出发 / 领奖' }}
          </button>
          <button
            type="button"
            class="btn btn-secondary btn-sm"
            :disabled="busy !== ''"
            @click="runStreakBonus"
          >
            <Gift class="h-4 w-4 text-pink-500" />
            {{ busy === 'streak' ? '执行中...' : '连登兑换与抽奖' }}
          </button>
          <button
            type="button"
            class="btn btn-primary btn-sm"
            :disabled="busy !== ''"
            @click="runAllGrowth"
          >
            <Play class="h-4 w-4" />
            {{ busy === 'growth' ? '执行中...' : '一键做成长任务' }}
          </button>
        </div>
      </div>

      <!-- Real-Time Batch Progress Banner for all 4 buttons (签到 / 猫猫旅行 / 连登兑换 / 成长任务) -->
      <div
        v-if="activeJob"
        class="flex flex-col gap-2 rounded-xl border border-indigo-200/80 bg-indigo-50/75 px-4 py-2.5 text-xs dark:border-indigo-800/50 dark:bg-indigo-950/35"
      >
        <div class="flex flex-wrap items-center justify-between gap-2">
          <div class="flex items-center gap-2 font-semibold text-indigo-900 dark:text-indigo-200">
            <RefreshCw v-if="!activeJob.finished" class="h-3.5 w-3.5 animate-spin text-indigo-600" />
            <CheckCircle2 v-else class="h-3.5 w-3.5 text-emerald-600" />
            <span>{{ activeJob.label }}</span>
            <span class="font-mono text-indigo-600 dark:text-indigo-300">
              {{ activeJob.done }} / {{ activeJob.total }} ({{ activeJob.percent }}%)
            </span>
          </div>
          <div class="flex flex-wrap items-center gap-3 font-mono text-[11px]">
            <span class="text-emerald-600 dark:text-emerald-400">成功/执行 {{ activeJob.ok }}</span>
            <span v-if="activeJob.skipped > 0" class="text-gray-500">已完/跳过 {{ activeJob.skipped }}</span>
            <span v-if="activeJob.failed > 0" class="text-red-500">失败 {{ activeJob.failed }}</span>
            <span class="text-gray-400">{{ ((activeJob.elapsed_ms || 0) / 1000).toFixed(1) }}s</span>
            <button
              v-if="activeJob.finished"
              type="button"
              class="text-gray-400 hover:text-gray-700 dark:hover:text-white"
              @click="activeJob = null"
            >
              关闭
            </button>
          </div>
        </div>
        <div class="h-1.5 w-full overflow-hidden rounded-full bg-indigo-100 dark:bg-dark-700">
          <div
            class="h-full rounded-full transition-all duration-300"
            :class="activeJob.finished ? 'bg-emerald-500' : 'bg-gradient-to-r from-primary-500 to-indigo-500'"
            :style="{ width: Math.max(4, activeJob.percent || 0) + '%' }"
          />
        </div>
        <div v-if="activeJob.finished && activeJob.summary?.msg" class="text-xs text-gray-600 dark:text-gray-300">
          {{ activeJob.summary.msg }}
        </div>
      </div>

      <!-- Row 1: 4 Summary KPI Cards (能量 / 连续登录 / 抽奖与补签 / 猫猫旅行) -->
      <div class="grid grid-cols-2 gap-4 lg:grid-cols-4">
        <!-- 能量余额 -->
        <div class="card p-4">
          <div class="flex items-center gap-3">
            <div class="rounded-xl bg-amber-100 p-2.5 dark:bg-amber-900/30">
              <Zap class="h-5 w-5 text-amber-600 dark:text-amber-400" />
            </div>
            <div class="min-w-0">
              <p class="text-xs font-medium text-gray-500 dark:text-dark-400">猫猫能量</p>
              <p class="font-mono text-2xl font-bold text-gray-900 dark:text-white">
                {{ summary?.energy ?? 0 }}
              </p>
              <p class="truncate text-xs text-gray-400">
                当前查看: {{ activeAccountLabel }}
              </p>
            </div>
          </div>
        </div>

        <!-- 连续登录 -->
        <div class="card p-4">
          <div class="flex items-center gap-3">
            <div class="rounded-xl bg-emerald-100 p-2.5 dark:bg-emerald-900/30">
              <Flame class="h-5 w-5 text-emerald-600 dark:text-emerald-400" />
            </div>
            <div class="min-w-0">
              <p class="text-xs font-medium text-gray-500 dark:text-dark-400">成长连登</p>
              <p class="font-mono text-2xl font-bold text-gray-900 dark:text-white">
                {{ summary?.streak_days ?? 0 }}
                <span class="text-sm font-normal text-gray-400">天</span>
              </p>
              <p class="truncate text-xs text-emerald-600 dark:text-emerald-400">
                补签卡 {{ summary?.makeup_cards ?? 0 }} 张
              </p>
            </div>
          </div>
        </div>

        <!-- 抽奖次数 -->
        <div class="card p-4">
          <div class="flex items-center gap-3">
            <div class="rounded-xl bg-pink-100 p-2.5 dark:bg-pink-900/30">
              <Gift class="h-5 w-5 text-pink-600 dark:text-pink-400" />
            </div>
            <div class="min-w-0">
              <p class="text-xs font-medium text-gray-500 dark:text-dark-400">抽奖次数</p>
              <p class="font-mono text-2xl font-bold text-gray-900 dark:text-white">
                {{ summary?.lottery_chances ?? 0 }}
                <span class="text-sm font-normal text-gray-400">次</span>
              </p>
              <p class="truncate text-xs text-gray-400">
                7d / 14d / 28d 阶梯奖励
              </p>
            </div>
          </div>
        </div>

        <!-- 猫猫旅行状态 -->
        <div class="card p-4">
          <div class="flex items-center gap-3">
            <div class="rounded-xl bg-primary-100 p-2.5 dark:bg-primary-900/30">
              <Cat class="h-5 w-5 text-primary-600 dark:text-primary-400" />
            </div>
            <div class="min-w-0">
              <p class="text-xs font-medium text-gray-500 dark:text-dark-400">猫猫旅行</p>
              <p class="truncate text-base font-bold text-gray-900 dark:text-white">
                {{ travelStateText }}
              </p>
              <p class="truncate text-xs text-primary-600 dark:text-primary-400">
                {{ travelSubText }}
              </p>
            </div>
          </div>
        </div>
      </div>

      <!-- Row 2: 猫猫旅行详情 & 连登阶梯奖励 -->
      <div class="grid grid-cols-1 gap-6 lg:grid-cols-2">
        <!-- Cat Travel Panel -->
        <div class="card p-5">
          <div class="mb-4 flex items-center justify-between">
            <div>
              <h3 class="text-sm font-semibold text-gray-900 dark:text-white">猫猫旅行详情</h3>
              <p class="text-xs text-gray-500 dark:text-dark-400">
                后台调度器每天 09:00 / 21:00 自动派出旅行并在归来后自动领奖
              </p>
            </div>
            <span class="badge" :class="travelBadgeClass">{{ travelStateText }}</span>
          </div>

          <div class="grid grid-cols-2 gap-3 text-xs sm:grid-cols-3">
            <div class="rounded-xl bg-gray-50 p-3 dark:bg-dark-800/70">
              <div class="text-gray-400">当前目的地</div>
              <div class="mt-1 font-semibold text-gray-900 dark:text-white">
                {{ travel?.location?.name || '未出发' }}
              </div>
            </div>
            <div class="rounded-xl bg-gray-50 p-3 dark:bg-dark-800/70">
              <div class="text-gray-400">预计奖励</div>
              <div class="mt-1 font-mono font-semibold text-emerald-600 dark:text-emerald-400">
                {{ travel?.reward_credit != null ? `+${travel.reward_credit} 积分` : '—' }}
              </div>
            </div>
            <div class="rounded-xl bg-gray-50 p-3 dark:bg-dark-800/70">
              <div class="text-gray-400">今日次数状态</div>
              <div class="mt-1 font-semibold text-gray-900 dark:text-white">
                {{ travel?.daily_limit_reached ? '今日已达上限' : '可继续出发' }}
              </div>
            </div>
          </div>

          <div
            v-if="travel?.state === 'traveling' && travel?.arrive_at"
            class="mt-3 flex items-center justify-between rounded-xl border border-primary-200/70 bg-primary-50/50 px-3.5 py-2.5 text-xs dark:border-primary-800/50 dark:bg-primary-950/30"
          >
            <span class="text-primary-800 dark:text-primary-200">
              猫猫正在前往「{{ travel.location?.name || '旅途中' }}」，预计抵达：
            </span>
            <span class="font-mono font-semibold text-primary-700 dark:text-primary-300">
              {{ fmtEpoch(travel.arrive_at) }}
            </span>
          </div>

          <div class="mt-4 flex flex-wrap items-center justify-between gap-2">
            <span class="text-xs text-gray-400">
              作用范围：{{ selectedUid === 'all' ? '全部参与任务的 CN 账号' : `仅当前账号 (${activeAccountLabel})` }}
            </span>
            <button
              type="button"
              class="btn btn-primary btn-sm"
              :disabled="busy !== ''"
              @click="runCatTravel"
            >
              <Cat class="h-3.5 w-3.5" />
              {{ busy === 'travel' ? '执行中...' : '立即执行猫猫日常' }}
            </button>
          </div>
        </div>

        <!-- Streak Tiers Panel -->
        <div class="card p-5">
          <div class="mb-4 flex items-center justify-between">
            <div>
              <h3 class="text-sm font-semibold text-gray-900 dark:text-white">连登阶梯奖励（7天 / 14天 / 28天）</h3>
              <p class="text-xs text-gray-500 dark:text-dark-400">
                每日活跃上报自动累计连登天数，达标可一键兑换积分、能量与抽奖机会
              </p>
            </div>
            <button
              type="button"
              class="btn btn-secondary btn-sm shrink-0 whitespace-nowrap"
              :disabled="busy !== ''"
              @click="runStreakBonus"
            >
              <Gift class="h-3.5 w-3.5 text-pink-500" />
              一键兑换 / 抽奖
            </button>
          </div>

          <div class="grid grid-cols-3 gap-3">
            <div
              v-for="t in tierList"
              :key="t.tier"
              class="rounded-xl border p-3.5 text-center transition-colors"
              :class="
                tierStatusOf(t.tier) === 'claimed'
                  ? 'border-emerald-200 bg-emerald-50/50 dark:border-emerald-800/50 dark:bg-emerald-950/25'
                  : tierStatusOf(t.tier) === 'available' || tierStatusOf(t.tier) === 'claimable'
                    ? 'border-primary-300 bg-primary-50/60 dark:border-primary-700 dark:bg-primary-950/30'
                    : 'border-gray-200 bg-gray-50/70 dark:border-dark-700 dark:bg-dark-800/50'
              "
            >
              <div class="font-mono text-sm font-bold text-gray-900 dark:text-white">{{ t.days }} 天</div>
              <div class="mt-1 space-y-0.5 text-[11px] text-gray-500 dark:text-dark-400">
                <div v-if="t.credit > 0" class="font-semibold text-emerald-600 dark:text-emerald-400">
                  +{{ t.credit }} 积分
                </div>
                <div>+{{ t.energy || 0 }} 能量 · {{ t.chances || 0 }} 抽奖</div>
              </div>
              <div class="mt-2">
                <span class="badge text-[10px]" :class="tierBadgeClass(tierStatusOf(t.tier))">
                  {{ tierStatusLabel(tierStatusOf(t.tier)) }}
                </span>
              </div>
            </div>
          </div>
        </div>
      </div>

      <!-- Row 3: Growth Tasks List -->
      <div class="card overflow-hidden">
        <div class="card-header flex flex-wrap items-center justify-between gap-2">
          <div>
            <h3 class="text-sm font-semibold text-gray-900 dark:text-white">成长任务与福利清单</h3>
            <p class="text-xs text-gray-500 dark:text-dark-400">
              共 {{ tasks.length }} 项任务（按当前选中账号展示实时进度；选「全部账号」点击一键执行可批量跑完所有账号）
            </p>
          </div>
          <label class="flex cursor-pointer items-center gap-1.5 text-xs text-gray-600 dark:text-gray-300">
            <input v-model="autoClaim" type="checkbox" class="rounded text-primary-600" />
            完成后自动领奖
          </label>
        </div>

        <div class="overflow-x-auto">
          <table class="table">
            <thead>
              <tr>
                <th>任务名称</th>
                <th>说明</th>
                <th class="text-center">奖励</th>
                <th class="text-center">进度</th>
                <th class="text-center">状态</th>
                <th class="text-right">操作</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="loading && !tasks.length">
                <td colspan="6" class="py-10 text-center text-gray-400">正在拉取成长任务与猫猫旅行状态...</td>
              </tr>
              <tr v-else-if="!tasks.length">
                <td colspan="6" class="py-10 text-center text-gray-400">暂无可展示的成长任务</td>
              </tr>
              <tr v-for="t in tasks" :key="t.task_code">
                <td class="whitespace-nowrap font-medium text-gray-900 dark:text-white">
                  <div>{{ t.name }}</div>
                  <div class="font-mono text-[10px] text-gray-400">{{ t.task_code }}</div>
                </td>
                <td class="max-w-xs text-xs text-gray-500 dark:text-dark-400">
                  {{ t.description || '—' }}
                  <div v-if="t.unforgeable && t.reason" class="mt-0.5 text-[11px] text-amber-600 dark:text-amber-400">
                    {{ t.reason }}
                  </div>
                </td>
                <td class="whitespace-nowrap text-center font-mono text-xs">
                  <span v-if="t.reward_credit > 0" class="font-semibold text-emerald-600 dark:text-emerald-400">
                    +{{ t.reward_credit }} 积分
                  </span>
                  <span v-if="t.reward_credit > 0 && t.reward_energy > 0" class="mx-1 text-gray-300">/</span>
                  <span v-if="t.reward_energy > 0" class="font-semibold text-amber-600 dark:text-amber-400">
                    +{{ t.reward_energy }} 能量
                  </span>
                </td>
                <td class="whitespace-nowrap text-center font-mono text-xs">
                  {{ t.current ?? 0 }} / {{ t.target ?? 1 }}
                </td>
                <td class="whitespace-nowrap text-center">
                  <span class="badge" :class="taskStatusClass(t.status)">
                    {{ taskStatusLabel(t.status) }}
                  </span>
                </td>
                <td class="whitespace-nowrap text-right">
                  <button
                    v-if="t.status === 'completed' || t.status === 'claimable'"
                    type="button"
                    class="btn btn-primary px-2.5 py-1 text-xs"
                    :disabled="busy !== ''"
                    @click="claimOne(t.task_code)"
                  >
                    领取奖励
                  </button>
                  <span v-else class="text-xs text-gray-400">
                    {{ t.status === 'claimed' || t.status === 'rewarded' ? '已领' : '—' }}
                  </span>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>

      <!-- Row 4: Recent Activity & Scheduler Logs -->
      <div class="grid grid-cols-1 gap-6 lg:grid-cols-2">
        <!-- Recent Checkin / Activity History -->
        <div class="card overflow-hidden">
          <div class="card-header flex items-center justify-between">
            <div>
              <h3 class="text-sm font-semibold text-gray-900 dark:text-white">今日签到与任务记录</h3>
              <p class="text-xs text-gray-500 dark:text-dark-400">最近 30 条执行流水</p>
            </div>
            <button type="button" class="btn btn-secondary btn-sm" @click="loadHistory">
              <RefreshCw class="h-3.5 w-3.5" /> 刷新
            </button>
          </div>
          <div class="max-h-72 overflow-y-auto divide-y divide-gray-100 dark:divide-dark-800">
            <div v-if="!historyRows.length" class="py-10 text-center text-xs text-gray-400">
              今日暂无任务流水
            </div>
            <div
              v-for="(h, idx) in historyRows"
              :key="idx"
              class="flex items-center justify-between gap-2 px-4 py-2.5 text-xs"
            >
              <div class="min-w-0">
                <span class="font-medium text-gray-900 dark:text-white">{{ h.nickname || (h.uid || '').slice(0, 8) }}</span>
                <span class="mx-1.5 text-gray-300">·</span>
                <span class="text-gray-500 dark:text-dark-400">{{ h.task }}</span>
                <span class="ml-1.5 text-[11px] text-gray-400">{{ h.message }}</span>
              </div>
              <div class="flex shrink-0 items-center gap-2">
                <span
                  class="badge text-[10px]"
                  :class="
                    h.ok
                      ? 'bg-emerald-100 text-emerald-700 dark:bg-emerald-900/30 dark:text-emerald-300'
                      : 'bg-red-100 text-red-700 dark:bg-red-900/30 dark:text-red-300'
                  "
                >
                  {{ h.ok ? '成功' : '失败' }}
                </span>
                <span class="font-mono text-[11px] text-gray-400">{{ fmtTimeShort(h.ts) }}</span>
              </div>
            </div>
          </div>
        </div>

        <!-- Scheduler Auto-Run Logs -->
        <div class="card overflow-hidden">
          <div class="card-header flex items-center justify-between">
            <div>
              <h3 class="text-sm font-semibold text-gray-900 dark:text-white">自动巡检日志（猫猫 / 签到 / 连登）</h3>
              <p class="text-xs text-gray-500 dark:text-dark-400">
                上次巡检：{{ sched?.last_run || '—' }} · 下次：{{ sched?.next_run || '—' }}
              </p>
            </div>
            <button type="button" class="btn btn-secondary btn-sm" @click="triggerSchedNow">
              立即巡检
            </button>
          </div>
          <div class="max-h-72 overflow-y-auto bg-gray-50/70 p-3 font-mono text-[11px] leading-relaxed text-gray-700 dark:bg-dark-900/70 dark:text-gray-300">
            <div v-if="!schedLogs.length" class="py-10 text-center font-sans text-xs text-gray-400">
              暂无巡检日志
            </div>
            <div v-for="(ln, idx) in schedLogs" :key="idx" class="py-0.5 break-all">
              {{ ln }}
            </div>
          </div>
        </div>
      </div>
    </div>
  </AppLayout>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { RefreshCw, Sparkles, Cat, Gift, Play, Zap, Flame, CheckCircle2 } from 'lucide-vue-next'
import AppLayout from '@/components/layout/AppLayout.vue'
import BaseSelect from '@/components/common/BaseSelect.vue'
import { apiGet, apiPost, fmtTimeShort } from '@/api/client'
import { useAppStore } from '@/stores/app'

const app = useAppStore()
const loading = ref(false)
const busy = ref('')
const selectedUid = ref('all')
const autoClaim = ref(true)
const activeJob = ref<any>(null)
let jobPollTimer: number | null = null

const taskAccounts = ref<Array<{ uid: string; nickname: string }>>([])
const activeAccount = ref<any>(null)
const summary = ref<any>(null)
const tasks = ref<any[]>([])
const historyRows = ref<any[]>([])
const sched = ref<any>(app.cachedScheduler || null)

const accountOptions = computed(() => [
  { value: 'all', label: `全部 CN 账号 (${taskAccounts.value.length})` },
  ...taskAccounts.value.map((a) => ({
    value: a.uid,
    label: a.nickname ? `${a.nickname} (${a.uid.slice(0, 6)})` : a.uid.slice(0, 12)
  }))
])

const activeAccountLabel = computed(() => {
  if (!activeAccount.value) return '—'
  return activeAccount.value.nickname || String(activeAccount.value.uid || '').slice(0, 8)
})

const travel = computed(() => summary.value?.travel || {})

const travelStateText = computed(() => {
  const st = travel.value?.state
  if (st === 'traveling') return '旅行中'
  if (st === 'arrived' || st === 'returned' || st === 'reward_ready') return '已归来待领奖'
  if (st === 'idle' || st === 'home') return '在家休息'
  if (!st || st === 'unknown') return '未拉取'
  return String(st)
})

const travelSubText = computed(() => {
  const loc = travel.value?.location?.name
  if (travel.value?.state === 'traveling' && loc) {
    return `目的地: ${loc} (+${travel.value?.reward_credit ?? 0} 积分)`
  }
  if (travel.value?.daily_limit_reached) return '今日旅行已完成'
  return loc ? `上次去过: ${loc}` : '可出发旅行领积分'
})

const travelBadgeClass = computed(() => {
  const st = travel.value?.state
  if (st === 'traveling') return 'bg-primary-100 text-primary-700 dark:bg-primary-900/30 dark:text-primary-300'
  if (st === 'arrived' || st === 'returned' || st === 'reward_ready') return 'bg-amber-100 text-amber-700 dark:bg-amber-900/30 dark:text-amber-300'
  return 'bg-gray-100 text-gray-600 dark:bg-dark-700 dark:text-dark-300'
})

const tierList = computed(() => {
  if (Array.isArray(summary.value?.tiers) && summary.value.tiers.length) return summary.value.tiers
  return [
    { tier: '7d', days: 7, credit: 0, energy: 2, chances: 1 },
    { tier: '14d', days: 14, credit: 50, energy: 3, chances: 1 },
    { tier: '28d', days: 28, credit: 150, energy: 5, chances: 1 }
  ]
})

const schedLogs = computed(() => {
  const arr = sched.value?.logs || []
  return [...arr].reverse()
})

function tierStatusOf(tier: string): string {
  return String(summary.value?.tier_statuses?.[tier] || 'locked')
}

function tierStatusLabel(st: string): string {
  if (st === 'claimed' || st === 'redeemed') return '已兑换'
  if (st === 'available' || st === 'claimable' || st === 'unlocked') return '可兑换'
  return '未解锁'
}

function tierBadgeClass(st: string): string {
  if (st === 'claimed' || st === 'redeemed') return 'bg-emerald-100 text-emerald-700 dark:bg-emerald-900/30 dark:text-emerald-300'
  if (st === 'available' || st === 'claimable' || st === 'unlocked') return 'bg-primary-100 text-primary-700 dark:bg-primary-900/30 dark:text-primary-300'
  return 'bg-gray-100 text-gray-500 dark:bg-dark-700 dark:text-dark-400'
}

function taskStatusLabel(st: string): string {
  switch (st) {
    case 'claimed':
    case 'rewarded':
      return '已领取'
    case 'completed':
    case 'claimable':
      return '待领奖'
    case 'accepted':
    case 'in_progress':
      return '进行中'
    default:
      return st || '未开始'
  }
}

function taskStatusClass(st: string): string {
  if (st === 'claimed' || st === 'rewarded') return 'bg-emerald-100 text-emerald-700 dark:bg-emerald-900/30 dark:text-emerald-300'
  if (st === 'completed' || st === 'claimable') return 'bg-amber-100 text-amber-700 dark:bg-amber-900/30 dark:text-amber-300'
  return 'bg-gray-100 text-gray-600 dark:bg-dark-700 dark:text-dark-300'
}

function fmtEpoch(sec: number): string {
  if (!sec) return '—'
  const d = new Date(sec > 1e12 ? sec : sec * 1000)
  const p = (n: number) => String(n).padStart(2, '0')
  return `${p(d.getMonth() + 1)}/${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}`
}

function targetPayload(): Record<string, any> {
  return selectedUid.value && selectedUid.value !== 'all' ? { uid: selectedUid.value } : {}
}

async function loadTasks(manual = false) {
  loading.value = true
  try {
    const qs = new URLSearchParams({ realm: 'cn' })
    if (selectedUid.value && selectedUid.value !== 'all') qs.set('uid', selectedUid.value)
    const r = await apiGet(`/tasks?${qs.toString()}`, 20000)
    taskAccounts.value = r?.accounts || []
    activeAccount.value = r?.account || null
    summary.value = r?.summary || null
    tasks.value = r?.tasks || []
    if (manual) app.toast('success', '猫猫旅行与成长任务状态已刷新')
  } catch (e: any) {
    app.toast('error', '读取成长任务失败', e?.message)
  } finally {
    loading.value = false
  }
}

async function loadHistory() {
  try {
    const [hist, sc] = await Promise.all([
      apiGet('/activity/history?range=today&limit=30', 12000).catch(() => null),
      apiGet('/scheduler', 10000).catch(() => null)
    ])
    historyRows.value = hist?.events || hist?.rows || []
    if (sc) {
      sched.value = sc
      app.cachedScheduler = sc
    }
  } catch {}
}

function startPollingJob(job: any, onDone: (j: any) => void) {
  if (jobPollTimer) {
    clearInterval(jobPollTimer)
    jobPollTimer = null
  }
  activeJob.value = job
  jobPollTimer = window.setInterval(async () => {
    try {
      const r = await apiGet(`/accounts/batch-job?id=${encodeURIComponent(job.id)}`, 8000)
      if (!r?.job) {
        if (jobPollTimer) clearInterval(jobPollTimer)
        jobPollTimer = null
        busy.value = ''
        return
      }
      activeJob.value = r.job
      if (r.job.finished) {
        if (jobPollTimer) clearInterval(jobPollTimer)
        jobPollTimer = null
        busy.value = ''
        onDone(r.job)
        loadTasks()
        loadHistory()
      }
    } catch {}
  }, 700)
}

async function runCheckin() {
  busy.value = 'checkin'
  try {
    const payload = targetPayload()
    if (!payload.uid) {
      const r = await apiPost('/accounts/checkin', { async: true }, 15000)
      if (r?.async && r?.job) {
        startPollingJob(r.job, (j) => {
          const s = j.summary || {}
          app.toast(
            'success',
            `加油站签到完成 (${((j.elapsed_ms || 0) / 1000).toFixed(1)}s)`,
            `新签 ${s.checked || j.ok || 0} 个 · 已签跳过 ${s.skipped_today || j.skipped || 0} 个 · 失败 ${s.failed || j.failed || 0} 个`
          )
        })
        return
      }
    } else {
      const r = await apiPost('/accounts/checkin', payload, 30000)
      const item = (r?.results || [])[0]
      app.toast(item?.ok ? 'success' : 'warning', 'Buddy 加油站签到', item?.msg || item?.error || '已完成')
    }
    busy.value = ''
    await Promise.all([loadTasks(), loadHistory()])
  } catch (e: any) {
    busy.value = ''
    app.toast('error', '签到失败', e?.message)
  }
}

async function runCatTravel() {
  busy.value = 'travel'
  try {
    const payload = targetPayload()
    if (!payload.uid) {
      const r = await apiPost('/tasks/travel', { async: true }, 15000)
      if (r?.async && r?.job) {
        startPollingJob(r.job, (j) => {
          app.toast(
            'success',
            `猫猫日常完成 (${((j.elapsed_ms || 0) / 1000).toFixed(1)}s)`,
            j.summary?.msg || `执行 ${j.ok || 0} · 跳过 ${j.skipped || 0} · 失败 ${j.failed || 0}`
          )
        })
        return
      }
    }
    const r = await apiPost('/tasks/travel', payload, 60000)
    app.toast(r?.ok ? 'success' : 'warning', '猫猫旅行', r?.msg || '执行完成')
    busy.value = ''
    await Promise.all([loadTasks(), loadHistory()])
  } catch (e: any) {
    busy.value = ''
    app.toast('error', '猫猫旅行执行失败', e?.message)
  }
}

async function runStreakBonus() {
  busy.value = 'streak'
  try {
    const payload = targetPayload()
    if (!payload.uid) {
      const r = await apiPost('/tasks/streak-bonus', { async: true }, 15000)
      if (r?.async && r?.job) {
        startPollingJob(r.job, (j) => {
          app.toast(
            'success',
            `连登兑换与抽奖完成 (${((j.elapsed_ms || 0) / 1000).toFixed(1)}s)`,
            j.summary?.msg || `完成 ${j.ok || 0} · 无需操作 ${j.skipped || 0} · 失败 ${j.failed || 0}`
          )
        })
        return
      }
    }
    const r = await apiPost('/tasks/streak-bonus', payload, 60000)
    app.toast(r?.ok ? 'success' : 'warning', '连登兑换与抽奖', r?.msg || '执行完成')
    busy.value = ''
    await Promise.all([loadTasks(), loadHistory()])
  } catch (e: any) {
    busy.value = ''
    app.toast('error', '执行失败', e?.message)
  }
}

async function runAllGrowth() {
  busy.value = 'growth'
  try {
    const payload = targetPayload()
    if (!payload.uid) {
      const r = await apiPost('/tasks/run', { async: true, auto_claim: autoClaim.value }, 15000)
      if (r?.async && r?.job) {
        startPollingJob(r.job, (j) => {
          app.toast(
            'success',
            `成长任务完成 (${((j.elapsed_ms || 0) / 1000).toFixed(1)}s)`,
            j.summary?.msg || `完成 ${j.ok || 0} / ${j.total || 0}`
          )
        })
        return
      }
    }
    const r = await apiPost('/tasks/run', { ...payload, auto_claim: autoClaim.value }, 90000)
    app.toast(r?.ok ? 'success' : 'warning', '成长任务执行完成', r?.msg || '已完成')
    busy.value = ''
    await Promise.all([loadTasks(), loadHistory()])
  } catch (e: any) {
    busy.value = ''
    app.toast('error', '执行成长任务失败', e?.message)
  }
}

async function claimOne(code: string) {
  busy.value = 'claim'
  try {
    const r = await apiPost('/tasks/claim', { ...targetPayload(), code }, 30000)
    app.toast(r?.ok ? 'success' : 'warning', '领取奖励', r?.msg || '已完成')
    await loadTasks()
  } catch (e: any) {
    app.toast('error', '领奖失败', e?.message)
  } finally {
    busy.value = ''
  }
}

async function triggerSchedNow() {
  try {
    await apiPost('/scheduler/trigger', {})
    app.toast('success', '已触发后台自动巡检（签到 / 猫猫旅行 / 连登上报）')
    setTimeout(loadHistory, 2000)
  } catch (e: any) {
    app.toast('error', '触发失败', e?.message)
  }
}

onMounted(() => {
  loadTasks()
  loadHistory()
})

onBeforeUnmount(() => {
  if (jobPollTimer) clearInterval(jobPollTimer)
})
</script>
