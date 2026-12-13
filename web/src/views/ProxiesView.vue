<template>
  <AppLayout>
    <div class="space-y-4">
      <!-- Top Action Bar -->
      <div class="card p-4">
        <div class="flex flex-wrap items-center justify-between gap-3">
          <div>
            <h3 class="text-sm font-semibold text-gray-900 dark:text-white">
              代理槽管理（支持 HTTP / HTTPS / SOCKS5 / SOCKS5h）
            </h3>
            <p class="mt-0.5 text-xs text-gray-500 dark:text-dark-400">
              共 {{ slots.length }} 个槽位 · 启用 {{ enabledCount }} 个 · 每账号独立连接池隔离
            </p>
          </div>
          <div class="flex flex-wrap items-center gap-2">
            <button type="button" class="btn btn-secondary btn-sm" @click="addSlotRow">
              <Plus class="h-4 w-4" /> 添加代理槽
            </button>
            <button
              type="button"
              class="btn btn-secondary btn-sm"
              :disabled="batchOpen"
              @click="batchModalOpen = true"
            >
              <ListPlus class="h-4 w-4" /> 批量粘贴导入
            </button>
            <button
              type="button"
              class="btn btn-secondary btn-sm"
              :disabled="probing"
              @click="probeAll"
            >
              <Activity class="h-4 w-4" /> {{ probing ? '探测中...' : '全部测速探活' }}
            </button>
            <button
              type="button"
              class="btn btn-primary btn-sm"
              :disabled="saving"
              @click="saveSlots"
            >
              <Save class="h-4 w-4" /> {{ saving ? '保存中...' : '保存代理槽' }}
            </button>
          </div>
        </div>
      </div>

      <!-- Proxy Slots Table -->
      <div class="card overflow-hidden">
        <div class="overflow-x-auto">
          <table class="table">
            <thead>
              <tr>
                <th class="w-24">槽位 ID</th>
                <th class="w-36">备注名</th>
                <th>代理地址（http:// 或 socks5h://）</th>
                <th class="w-40">出口归属</th>
                <th class="w-20 text-center">已绑号</th>
                <th class="w-20 text-center">启用</th>
                <th class="w-28 text-right">操作</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="!slots.length">
                <td colspan="7" class="py-12 text-center text-gray-400">
                  暂无代理槽，点击右上角「添加代理槽」或「批量粘贴导入」
                </td>
              </tr>
              <tr v-for="(s, idx) in slots" :key="s.id || idx">
                <td class="font-mono text-xs font-semibold text-gray-900 dark:text-white">
                  {{ s.id }}
                </td>
                <td>
                  <input
                    v-model="s.name"
                    type="text"
                    class="input py-1.5 text-xs"
                    placeholder="备注（可选）"
                  />
                </td>
                <td>
                  <input
                    v-model="s.url"
                    type="text"
                    class="input py-1.5 font-mono text-xs"
                    placeholder="http://user:pass@host:port 或 socks5h://host:port"
                  />
                </td>
                <td>
                  <div v-if="s.ip || s.label" class="text-xs">
                    <div class="font-mono text-gray-800 dark:text-gray-200">{{ s.ip || '—' }}</div>
                    <div class="truncate text-[11px] text-gray-400">{{ s.label || s.country || '' }}</div>
                  </div>
                  <span v-else class="text-xs text-gray-400">未探测</span>
                </td>
                <td class="text-center font-mono text-xs font-semibold">
                  {{ s.bound ?? 0 }}
                </td>
                <td class="text-center">
                  <input
                    v-model="s.enabled"
                    type="checkbox"
                    class="h-4 w-4 rounded border-gray-300 text-primary-600 focus:ring-primary-500"
                  />
                </td>
                <td class="whitespace-nowrap text-right">
                  <div class="inline-flex items-center gap-1">
                    <button
                      type="button"
                      class="rounded-lg border border-gray-200 px-2 py-1 text-xs text-gray-600 hover:bg-gray-50 dark:border-dark-600 dark:text-gray-300 dark:hover:bg-dark-700"
                      @click="probeOne(s)"
                    >
                      测活
                    </button>
                    <button
                      type="button"
                      class="rounded-lg border border-red-200 px-2 py-1 text-xs text-red-600 hover:bg-red-50 dark:border-red-900/50 dark:text-red-400 dark:hover:bg-red-900/20"
                      @click="slots.splice(idx, 1)"
                    >
                      删
                    </button>
                  </div>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>
    </div>

    <!-- Batch Paste Modal -->
    <div v-if="batchModalOpen" class="modal-overlay" @click.self="batchModalOpen = false">
      <div class="modal-content max-w-lg">
        <div class="modal-header">
          <h3 class="modal-title">批量粘贴代理地址</h3>
          <button type="button" class="text-gray-400 hover:text-gray-600" @click="batchModalOpen = false">
            <X class="h-5 w-5" />
          </button>
        </div>
        <div class="modal-body space-y-3">
          <p class="text-xs text-gray-500 dark:text-dark-400">
            每行一条，支持 <code>http://...</code>、<code>https://...</code>、<code>socks5://...</code>、<code>socks5h://...</code>。导入后请点击「保存代理槽」。
          </p>
          <textarea
            v-model="batchText"
            rows="8"
            class="input font-mono text-xs"
            placeholder="http://user:pass@1.2.3.4:8080&#10;socks5h://user:pass@5.6.7.8:1080"
          />
        </div>
        <div class="modal-footer">
          <button type="button" class="btn btn-secondary btn-sm" @click="batchModalOpen = false">取消</button>
          <button type="button" class="btn btn-primary btn-sm" @click="applyBatchPaste">
            加入列表
          </button>
        </div>
      </div>
    </div>
  </AppLayout>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { Plus, ListPlus, Activity, Save, X } from 'lucide-vue-next'
import AppLayout from '@/components/layout/AppLayout.vue'
import { apiPost } from '@/api/client'
import { useAppStore } from '@/stores/app'

const app = useAppStore()
const slots = ref<any[]>(
  (app.cachedProxySlots || []).map((s: any) => ({ ...s, enabled: s.enabled !== false }))
)
const saving = ref(false)
const probing = ref(false)
const batchOpen = ref(false)
const batchModalOpen = ref(false)
const batchText = ref('')

const enabledCount = computed(() => slots.value.filter((s) => s.enabled !== false).length)

function nextSlotId(): string {
  let maxN = 0
  for (const s of slots.value) {
    const m = /^slot-(\d+)$/.exec(String(s.id || ''))
    if (m) maxN = Math.max(maxN, Number(m[1]))
  }
  return `slot-${maxN + 1}`
}

async function loadSlots(force = true) {
  try {
    const list = await app.fetchProxySlots(force)
    slots.value = (list || []).map((s: any) => ({
      ...s,
      enabled: s.enabled !== false
    }))
  } catch (e: any) {
    app.toast('error', '加载代理槽失败', e?.message)
  }
}

function addSlotRow() {
  slots.value.push({
    id: nextSlotId(),
    name: '',
    url: '',
    enabled: true,
    bound: 0
  })
}

function applyBatchPaste() {
  const lines = batchText.value
    .split(/\r?\n/)
    .map((l) => l.trim())
    .filter(Boolean)
  let added = 0
  const existingUrls = new Set(slots.value.map((s) => String(s.url || '').trim()))
  for (const line of lines) {
    if (existingUrls.has(line)) continue
    existingUrls.add(line)
    slots.value.push({
      id: nextSlotId(),
      name: '',
      url: line,
      enabled: true,
      bound: 0
    })
    added++
  }
  batchText.value = ''
  batchModalOpen.value = false
  app.toast('success', `已加入 ${added} 个代理槽，请点击「保存代理槽」`)
}

async function saveSlots() {
  saving.value = true
  try {
    const clean = slots.value
      .filter((s) => String(s.url || '').trim())
      .map((s) => ({
        id: s.id,
        name: String(s.name || '').trim(),
        url: String(s.url || '').trim(),
        enabled: s.enabled !== false
      }))
    await apiPost('/proxy/slots/save', { slots: clean })
    app.toast('success', `已保存 ${clean.length} 个代理槽`)
    await loadSlots()
  } catch (e: any) {
    app.toast('error', '保存代理槽失败', e?.message)
  } finally {
    saving.value = false
  }
}

async function probeOne(s: any) {
  if (!s.url) return
  try {
    const r = await apiPost('/proxy/slots/test', { id: s.id, url: s.url }, 30000)
    const item = r?.slot || (r?.results || [])[0] || r
    if (item?.ip) {
      s.ip = item.ip
      s.label = item.label || item.country || ''
      app.toast('success', `${s.id} 连通正常`, `${item.ip} · ${s.label}`)
    } else {
      app.toast('warning', `${s.id} 探测未返回 IP`, item?.error || '')
    }
  } catch (e: any) {
    app.toast('error', `${s.id} 测活失败`, e?.message)
  }
}

async function probeAll() {
  probing.value = true
  try {
    await apiPost('/proxy/slots/test', {}, 90000)
    app.toast('success', '全部代理槽探测完成')
    await loadSlots()
  } catch (e: any) {
    app.toast('error', '批量探测失败', e?.message)
  } finally {
    probing.value = false
  }
}

onMounted(() => loadSlots(slots.value.length === 0))
</script>
