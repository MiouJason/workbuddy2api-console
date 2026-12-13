<template>
  <AppLayout>
    <div class="space-y-6">
      <!-- Range Selector + Archive Status Card -->
      <div class="grid grid-cols-1 gap-4 lg:grid-cols-3">
        <!-- Range Controls + Summary KPIs -->
        <div class="card p-5 lg:col-span-2">
          <div class="mb-4 flex flex-wrap items-center justify-between gap-2">
            <div>
              <h3 class="text-sm font-semibold text-gray-900 dark:text-white">用量统计汇总</h3>
              <p class="text-xs text-gray-500 dark:text-dark-400">基于 usage.jsonl 增量引擎与历史月度归档</p>
            </div>
            <div class="tabs">
              <button
                v-for="r in ranges"
                :key="r.key"
                type="button"
                class="tab px-3 py-1 text-xs"
                :class="{ 'tab-active': activeRange === r.key }"
                @click="selectRange(r.key)"
              >
                {{ r.label }}
              </button>
            </div>
          </div>

          <div class="grid grid-cols-2 gap-3 sm:grid-cols-4">
            <div class="rounded-xl bg-gray-50 p-3 dark:bg-dark-800/70">
              <div class="text-xs text-gray-500 dark:text-dark-400">请求数</div>
              <div class="mt-1 font-mono text-lg font-bold text-gray-900 dark:text-white">
                {{ fmtCompact(winSummary?.requests ?? 0) }}
              </div>
              <div class="text-[11px] text-red-500" v-if="(winSummary?.errors || 0) > 0">
                失败 {{ fmtCompact(winSummary.errors) }}
              </div>
            </div>
            <div class="rounded-xl bg-gray-50 p-3 dark:bg-dark-800/70">
              <div class="text-xs text-gray-500 dark:text-dark-400">总 Token</div>
              <div class="mt-1 font-mono text-lg font-bold text-gray-900 dark:text-white">
                {{ fmtCompact(winSummary?.total_tokens ?? 0) }}
              </div>
              <div class="text-[11px] text-primary-600 dark:text-primary-400">
                缓存 {{ winSummary?.cache_hit_pct != null ? `${Number(winSummary.cache_hit_pct).toFixed(1)}%` : '—' }}
              </div>
            </div>
            <div class="rounded-xl bg-gray-50 p-3 dark:bg-dark-800/70">
              <div class="text-xs text-gray-500 dark:text-dark-400">平均首字 (TTFT)</div>
              <div class="mt-1 font-mono text-lg font-bold text-gray-900 dark:text-white">
                {{ winSummary?.ttft_ms_avg ? `${(winSummary.ttft_ms_avg / 1000).toFixed(2)}s` : '—' }}
              </div>
              <div class="text-[11px] text-gray-400">
                速率 {{ winSummary?.speed_avg ? `${Number(winSummary.speed_avg).toFixed(0)} tok/s` : '—' }}
              </div>
            </div>
            <div class="rounded-xl bg-gray-50 p-3 dark:bg-dark-800/70">
              <div class="text-xs text-gray-500 dark:text-dark-400">估算价值</div>
              <div class="mt-1 font-mono text-lg font-bold text-emerald-600 dark:text-emerald-400">
                ¥{{ Number(winSummary?.cost_cny || 0).toFixed(2) }}
              </div>
              <div class="text-[11px] text-gray-400">
                积分 {{ Number(winSummary?.credit || 0).toFixed(1) }}
              </div>
            </div>
          </div>
        </div>

        <!-- Monthly Gzip Archive Control -->
        <div class="card p-5">
          <div class="mb-2 flex items-center justify-between">
            <h3 class="text-sm font-semibold text-gray-900 dark:text-white">按月归档瘦身</h3>
            <span class="badge badge-primary">自动启用</span>
          </div>
          <p class="mb-3 text-xs text-gray-500 dark:text-dark-400">
            热日志超 30 天或超 250 MB 自动按月压缩为 <code>.jsonl.gz</code>，总计不丢。
          </p>
          <div class="mb-3 grid grid-cols-2 gap-2 text-xs">
            <div class="rounded-xl bg-gray-50 p-2.5 dark:bg-dark-800/70">
              <div class="text-gray-400">当前热日志</div>
              <div class="mt-0.5 font-mono text-sm font-bold text-gray-900 dark:text-white">
                {{ Number(archiveStatus?.hot_mb || 0).toFixed(1) }} MB
              </div>
            </div>
            <div class="rounded-xl bg-gray-50 p-2.5 dark:bg-dark-800/70">
              <div class="text-gray-400">历史压缩包</div>
              <div class="mt-0.5 font-mono text-sm font-bold text-gray-900 dark:text-white">
                {{ archiveStatus?.archive_count || 0 }} 个 ({{ Number(archiveStatus?.archive_mb || 0).toFixed(1) }} MB)
              </div>
            </div>
          </div>
          <button
            type="button"
            class="btn btn-primary btn-sm w-full"
            :disabled="archiving"
            @click="triggerArchive"
          >
            <Archive class="h-4 w-4" />
            {{ archiving ? '压缩归档中...' : '立即归档瘦身' }}
          </button>
        </div>
      </div>

      <!-- Recent Requests Full Table with Filter & Pagination -->
      <div class="card overflow-hidden">
        <div class="card-header flex flex-wrap items-center justify-between gap-3">
          <div>
            <h3 class="text-sm font-semibold text-gray-900 dark:text-white">调用明细流水</h3>
            <p class="text-xs text-gray-500 dark:text-dark-400">共 {{ fmtCompact(recentTotal) }} 条记录</p>
          </div>
          <div class="flex flex-wrap items-center gap-2">
            <input
              v-model="query"
              type="search"
              class="input w-48 py-1.5 text-xs"
              placeholder="筛选模型 / 账号..."
              @keydown.enter="page = 1; loadRecent()"
            />
            <div class="w-32">
              <BaseSelect
                v-model="outcome"
                :options="[
                  { value: '', label: '全部结果' },
                  { value: 'completed', label: '成功' },
                  { value: 'failed', label: '失败' }
                ]"
                :searchable="false"
                size="sm"
                @change="page = 1; loadRecent()"
              />
            </div>
            <button type="button" class="btn btn-secondary btn-sm" :disabled="loadingRecent" @click="loadRecent(true)">
              <RefreshCw class="h-3.5 w-3.5" :class="{ 'animate-spin': loadingRecent }" />
              刷新
            </button>
          </div>
        </div>

        <div class="overflow-x-auto">
          <table class="table">
            <thead>
              <tr>
                <th>时间</th>
                <th>模型</th>
                <th>账号</th>
                <th>代理槽</th>
                <th>结果</th>
                <th class="text-right">首字</th>
                <th class="text-right">总耗时</th>
                <th class="text-right">输入/缓存</th>
                <th class="text-right">输出</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="loadingRecent && !recentRows.length">
                <td colspan="9" class="py-10 text-center text-gray-400">正在加载调用明细...</td>
              </tr>
              <tr v-else-if="!recentRows.length">
                <td colspan="9" class="py-10 text-center text-gray-400">暂无记录</td>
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
                    :title="r.error || ''"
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
                <td class="whitespace-nowrap text-right font-mono text-xs">
                  {{ fmtCompact(r.prompt_tokens) }}
                  <span v-if="r.cached_tokens" class="text-primary-600 dark:text-primary-400">
                    ({{ fmtCompact(r.cached_tokens) }})
                  </span>
                </td>
                <td class="whitespace-nowrap text-right font-mono text-xs font-medium">
                  {{ fmtCompact(r.completion_tokens) }}
                </td>
              </tr>
            </tbody>
          </table>
        </div>

        <div class="flex items-center justify-between border-t border-gray-100 px-4 py-3 text-xs text-gray-500 dark:border-dark-700">
          <span>第 {{ page }} 页 · 每页 25 条</span>
          <div class="flex gap-1.5">
            <button type="button" class="btn btn-secondary btn-sm px-3 py-1 text-xs" :disabled="page <= 1" @click="page--; loadRecent()">
              上一页
            </button>
            <button type="button" class="btn btn-secondary btn-sm px-3 py-1 text-xs" :disabled="recentRows.length < 25" @click="page++; loadRecent()">
              下一页
            </button>
          </div>
        </div>
      </div>
    </div>
  </AppLayout>
</template>

<script setup lang="ts">
import { onMounted, ref } from 'vue'
import { Archive, RefreshCw } from 'lucide-vue-next'
import AppLayout from '@/components/layout/AppLayout.vue'
import BaseSelect from '@/components/common/BaseSelect.vue'
import { apiGet, apiPost, fmtCompact, fmtTimeShort } from '@/api/client'
import { useAppStore } from '@/stores/app'

const app = useAppStore()
const ranges = [
  { key: 'today', label: '今日' },
  { key: '3d', label: '近 3 日' },
  { key: '7d', label: '近 7 日' },
  { key: '30d', label: '近 30 日' },
  { key: 'all', label: '全部' }
]

const activeRange = ref('today')
const winSummary = ref<any>(null)
const archiveStatus = ref<any>(null)
const archiving = ref(false)
const recentRows = ref<any[]>([])
const recentTotal = ref(0)
const loadingRecent = ref(false)
const page = ref(1)
const query = ref('')
const outcome = ref('')

async function loadAnalytics() {
  try {
    const realm = app.activeRealm || 'cn'
    const r = await apiGet(`/usage/analytics?realm=${realm}&range=${activeRange.value}`, 35000)
    winSummary.value = r?.summary?.window || r?.summary?.all_time || null
  } catch {}
}

async function loadArchives() {
  try {
    archiveStatus.value = await apiGet('/usage/archives', 12000)
  } catch {}
}

async function loadRecent(manual = false) {
  loadingRecent.value = true
  const t0 = Date.now()
  try {
    const realm = app.activeRealm || 'cn'
    const qs = new URLSearchParams({
      realm,
      page: String(page.value),
      limit: '25'
    })
    if (query.value.trim()) qs.set('q', query.value.trim())
    if (outcome.value) qs.set('outcome', outcome.value)
    const r = await apiGet(`/usage/recent?${qs.toString()}`, 30000)
    recentRows.value = r?.rows || []
    recentTotal.value = Number(r?.total || recentRows.value.length)
    if (manual) {
      const elapsed = Date.now() - t0
      if (elapsed < 400) await new Promise((res) => setTimeout(res, 400 - elapsed))
      app.toast('success', '用量流水已刷新')
    }
  } catch (e: any) {
    app.toast('error', '读取用量明细失败', e?.message)
  } finally {
    loadingRecent.value = false
  }
}

function selectRange(key: string) {
  activeRange.value = key
  loadAnalytics()
}

async function triggerArchive() {
  archiving.value = true
  try {
    const r = await apiPost('/usage/archive', { keep_days: 30, max_mb: 250, force: true }, 180000)
    const res = r?.result || {}
    if (res.rotated) {
      app.toast(
        'success',
        '归档瘦身完成',
        `已压缩 ${fmtCompact(res.archived_rows)} 条，热日志 ${(res.before_bytes / 1048576).toFixed(1)} MB → ${(res.after_bytes / 1048576).toFixed(1)} MB`
      )
    } else {
      app.toast('info', '无需归档', res.reason || '数据均在保留期内')
    }
    await loadArchives()
  } catch (e: any) {
    app.toast('error', '归档失败', e?.message)
  } finally {
    archiving.value = false
  }
}

onMounted(() => {
  loadArchives()
  loadAnalytics()
  loadRecent()
})
</script>
