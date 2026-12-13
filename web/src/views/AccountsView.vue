<template>
  <AppLayout>
    <div class="flex flex-col gap-4 lg:h-[calc(100vh-64px-4rem)]">
      <!-- Top Filter & Action Bar (Sub2API flat single-row toolbar, no outer card box) -->
      <div class="flex flex-shrink-0 flex-wrap-reverse items-center justify-between gap-3">
        <!-- Left: Search + Dropdown Filters (exact Sub2API filter bar) -->
        <div class="flex flex-wrap items-center gap-2.5">
          <div class="relative w-full sm:w-56">
            <Search class="pointer-events-none absolute left-3 top-1/2 h-4 w-4 -translate-y-1/2 text-gray-400" />
            <input
              v-model="search"
              type="search"
              class="input py-2 pl-9 pr-3 text-sm"
              placeholder="搜索账号..."
              @input="page = 1"
            />
          </div>

          <div class="w-[132px]">
            <BaseSelect
              v-model="realmFilter"
              :options="realmOptions"
              :searchable="false"
              @change="page = 1"
            />
          </div>

          <div class="w-[168px]">
            <BaseSelect
              v-model="statusFilter"
              :options="statusOptions"
              :searchable="true"
              @change="page = 1"
            />
          </div>

          <div class="w-[152px]">
            <BaseSelect
              v-model="proxyFilter"
              :options="proxyFilterOptions"
              :searchable="true"
              @change="page = 1"
            />
          </div>
        </div>

        <!-- Right: Refresh + More Ops + Primary Add/Import (exact Sub2API right cluster) -->
        <div class="flex flex-wrap items-center gap-2">
          <button
            type="button"
            class="inline-flex items-center gap-1.5 rounded-lg border px-2.5 py-1.5 text-xs font-medium transition"
            :class="
              creditsAutoBadge.active
                ? 'border-emerald-200 bg-emerald-50/80 text-emerald-700 hover:bg-emerald-100/70 dark:border-emerald-800/60 dark:bg-emerald-950/40 dark:text-emerald-300'
                : 'border-gray-200 bg-gray-50 text-gray-500 hover:bg-gray-100 dark:border-dark-700 dark:bg-dark-800 dark:text-dark-400'
            "
            :title="creditsAutoBadge.title"
            @click="router.push('/settings')"
          >
            <span
              class="h-1.5 w-1.5 rounded-full"
              :class="creditsAutoBadge.active ? 'animate-pulse bg-emerald-500' : 'bg-gray-400'"
            />
            <span>{{ creditsAutoBadge.label }}</span>
          </button>

          <button
            type="button"
            class="btn btn-secondary px-2.5 py-2"
            :disabled="refreshing"
            @click="refreshAll(true)"
            title="刷新账号与实时指标"
          >
            <RefreshCw class="h-4 w-4" :class="{ 'animate-spin': refreshing || loading }" />
          </button>

          <button
            type="button"
            class="btn btn-secondary px-3 py-2 text-sm"
            :disabled="busyAction !== ''"
            @click="runBatchCheckin"
          >
            <Sparkles class="h-4 w-4 text-amber-500" />
            <span>{{ busyAction === 'checkin' ? '签到中...' : '加油站签到' }}</span>
          </button>

          <div class="relative" ref="moreMenuRef">
            <button
              type="button"
              class="btn btn-secondary px-3 py-2 text-sm"
              @click="moreMenuOpen = !moreMenuOpen"
            >
              <MoreHorizontal class="h-4 w-4" />
              <span>更多操作</span>
              <ChevronDown class="h-3.5 w-3.5 opacity-60" />
            </button>
            <div
              v-if="moreMenuOpen"
              class="absolute right-0 z-30 mt-2 w-52 rounded-xl border border-gray-200 bg-white py-1.5 shadow-lg dark:border-dark-700 dark:bg-dark-800"
            >
              <button type="button" class="dropdown-item w-full" @click="moreMenuOpen = false; openOAuthModal()">
                <Plus class="h-4 w-4 text-primary-500" /> OAuth 扫码添加
              </button>
              <button type="button" class="dropdown-item w-full" @click="moreMenuOpen = false; openApiKeyModal()">
                <KeyRound class="h-4 w-4 text-indigo-500" /> 添加静态 API Key
              </button>
              <div class="my-1 border-t border-gray-100 dark:border-dark-700" />
              <button type="button" class="dropdown-item w-full" @click="moreMenuOpen = false; runAssignSlots()">
                <Network class="h-4 w-4 text-primary-600" /> 循环分配代理槽
              </button>
              <button type="button" class="dropdown-item w-full" @click="moreMenuOpen = false; runBatchCredits()">
                <Coins class="h-4 w-4 text-amber-500" /> 一键刷新积分
              </button>
              <button type="button" class="dropdown-item w-full" @click="moreMenuOpen = false; runBatchRefresh()">
                <RefreshCw class="h-4 w-4 text-primary-500" /> 一键刷新凭证
              </button>
              <button type="button" class="dropdown-item w-full" @click="moreMenuOpen = false; runBatchTest()">
                <CheckCircle2 class="h-4 w-4 text-emerald-500" /> 一键批量测活
              </button>
              <button type="button" class="dropdown-item w-full" @click="moreMenuOpen = false; runExport()">
                <Download class="h-4 w-4 text-gray-500" /> 导出账号 JSON
              </button>
              <div class="my-1 border-t border-gray-100 dark:border-dark-700" />
              <button
                type="button"
                class="dropdown-item w-full text-red-600 dark:text-red-400"
                @click="moreMenuOpen = false; runCleanupDead()"
              >
                <Trash2 class="h-4 w-4" /> 一键清理失效号 (12153)
              </button>
            </div>
          </div>

          <button type="button" class="btn btn-primary px-3.5 py-2 text-sm" @click="openImportModal">
            <Upload class="h-4 w-4" />
            <span>添加/导入账号</span>
          </button>
        </div>
      </div>

      <!-- Real-Time Batch Progress Banner (credits / checkin / refresh / test) -->
      <div
        v-if="activeJob"
        class="flex flex-shrink-0 flex-col gap-2 rounded-xl border border-indigo-200/80 bg-indigo-50/75 px-4 py-2.5 text-xs dark:border-indigo-800/50 dark:bg-indigo-950/35"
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
            <span class="text-emerald-600 dark:text-emerald-400">成功 {{ activeJob.ok }}</span>
            <span v-if="activeJob.skipped > 0" class="text-gray-500">跳过 {{ activeJob.skipped }}</span>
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
      </div>

      <!-- Sub2API Batch Operations Bar (Bulk Edit + One-Click Batch Delete!) -->
      <div
        class="flex flex-shrink-0 flex-wrap items-center justify-between gap-2 rounded-xl border border-primary-200/80 bg-primary-50/75 px-4 py-2.5 text-xs dark:border-primary-800/50 dark:bg-primary-950/35"
      >
        <div class="flex flex-wrap items-center gap-3">
          <span class="font-semibold text-primary-900 dark:text-primary-200">
            {{ selectedUids.size > 0 ? `已选 ${selectedUids.size} 个账号` : '批量编辑账号' }}
          </span>
          <button
            type="button"
            class="font-medium text-primary-600 hover:underline dark:text-primary-400"
            @click="selectAllFiltered"
          >
            全选所有结果 ({{ filteredAccounts.length }})
          </button>
          <button
            v-if="selectedUids.size > 0"
            type="button"
            class="text-gray-500 hover:text-gray-800 dark:text-dark-400 dark:hover:text-white"
            @click="clearSelection"
          >
            取消选择
          </button>
        </div>
        <div class="flex flex-wrap items-center gap-2">
          <button
            v-if="selectedUids.size > 0"
            type="button"
            class="inline-flex items-center gap-1 rounded-lg bg-red-600 px-3 py-1.5 font-medium text-white shadow-sm hover:bg-red-700 disabled:opacity-50"
            :disabled="busyAction === 'batch-delete'"
            @click="runBatchDelete(false)"
          >
            <Trash2 class="h-3.5 w-3.5" />
            {{ busyAction === 'batch-delete' ? '删除中...' : `一键删除所选 (${selectedUids.size})` }}
          </button>
          <button
            v-else-if="filteredAccounts.length > 0 && statusFilter !== 'all'"
            type="button"
            class="inline-flex items-center gap-1 rounded-lg border border-red-300 bg-white px-3 py-1.5 font-medium text-red-600 hover:bg-red-50 disabled:opacity-50 dark:border-red-800/70 dark:bg-dark-800 dark:text-red-400"
            :disabled="busyAction === 'batch-delete'"
            @click="runBatchDelete(true)"
          >
            <Trash2 class="h-3.5 w-3.5" />
            一键删除筛选结果 ({{ filteredAccounts.length }})
          </button>
          <button
            v-if="selectedUids.size > 0"
            type="button"
            class="rounded-lg border border-primary-300 bg-white px-3 py-1.5 font-medium text-primary-700 hover:bg-primary-50 dark:border-primary-700 dark:bg-dark-800 dark:text-primary-300"
            @click="openBulkEditModal(false)"
          >
            编辑所选 ({{ selectedUids.size }})
          </button>
          <button
            type="button"
            class="rounded-lg bg-primary-600 px-3.5 py-1.5 font-medium text-white shadow-sm hover:bg-primary-700"
            @click="openBulkEditModal(true)"
          >
            批量更新 ({{ filteredAccounts.length }})
          </button>
        </div>
      </div>

      <!-- Main Table Card (Sub2API TablePageLayout scrollable container + sticky thead) -->
      <div class="card flex min-h-0 flex-1 flex-col overflow-hidden">
        <!-- Mobile Native Card View (< md) -->
        <div class="divide-y divide-gray-100 dark:divide-dark-700/70 md:hidden">
          <div v-if="loading && !accounts.length" class="py-12 text-center text-sm text-gray-400">
            正在加载 WB 账号列表...
          </div>
          <div v-else-if="!pagedAccounts.length" class="py-12 text-center text-sm text-gray-400">
            没有符合筛选条件的 WB 账号
          </div>
          <div v-for="a in pagedAccounts" :key="a.uid" class="space-y-2.5 p-3.5">
            <div class="flex items-start justify-between gap-2">
              <div class="min-w-0">
                <div class="flex flex-wrap items-center gap-1.5">
                  <span class="badge bg-emerald-100 text-emerald-700 dark:bg-emerald-900/30 dark:text-emerald-300">
                    {{ a.realm === 'cn' ? 'WB·CN' : 'WB·Intl' }}
                  </span>
                  <span class="truncate text-sm font-semibold text-gray-900 dark:text-white">
                    {{ a.nickname || a.uid.slice(0, 10) }}
                  </span>
                </div>
                <div class="mt-0.5 font-mono text-[11px] text-gray-400">
                  {{ a.proxySlot || '直连' }} · {{ a.uid.slice(0, 10) }}
                </div>
              </div>
              <div class="flex shrink-0 flex-col items-end gap-0.5">
                <span class="badge shrink-0" :class="accountStateOf(a).cls">
                  {{ accountStateOf(a).label }}
                </span>
                <span
                  v-if="modelCooldownSummary(a)"
                  class="text-[10px] text-amber-600 dark:text-amber-400"
                  :title="modelCooldownTooltip(a)"
                >
                  {{ modelCooldownSummary(a) }}
                </span>
              </div>
            </div>
            <div class="grid grid-cols-3 gap-2 rounded-xl bg-gray-50 p-2 text-center text-[11px] dark:bg-dark-800/70">
              <div>
                <div class="text-gray-400">可用积分</div>
                <div class="font-mono font-semibold text-emerald-600 dark:text-emerald-400">
                  {{ a.credits?.remain != null ? Number(a.credits.remain).toFixed(0) : '—' }}
                </div>
              </div>
              <div>
                <div class="text-gray-400">60m 首字</div>
                <div class="font-mono font-semibold text-gray-800 dark:text-gray-200">
                  {{ fmtTtft(liveOf(a.uid)?.ttft_avg_ms) }}
                </div>
              </div>
              <div>
                <div class="text-gray-400">今日签到</div>
                <div class="font-medium" :class="isCheckedToday(a) ? 'text-emerald-600' : 'text-gray-400'">
                  {{ isCheckedToday(a) ? '已签' : '未签' }}
                </div>
              </div>
            </div>
            <div class="flex items-center justify-between gap-2">
              <button
                type="button"
                class="text-xs font-medium text-primary-600 dark:text-primary-400"
                @click="openEditModal(a)"
              >
                编辑配置
              </button>
              <div class="flex items-center gap-1.5">
                <button
                  type="button"
                  class="rounded-lg border border-gray-200 px-2.5 py-1 text-xs dark:border-dark-600"
                  @click="toggleEnabled(a)"
                >
                  {{ a.enabled ? '停用' : '启用' }}
                </button>
                <button
                  type="button"
                  class="rounded-lg border border-gray-200 px-2.5 py-1 text-xs dark:border-dark-600"
                  @click="testOne(a.uid)"
                >
                  测活
                </button>
                <button
                  type="button"
                  class="rounded-lg border border-red-200 px-2.5 py-1 text-xs text-red-600 dark:border-red-900/50 dark:text-red-400"
                  @click="deleteOne(a)"
                >
                  删除
                </button>
              </div>
            </div>
          </div>
        </div>

        <!-- Desktop Sub2API Enterprise Table (md+, exact Sub2API DataTable header & alignment) -->
        <div class="hidden min-h-0 flex-1 overflow-auto md:block">
          <table class="w-full min-w-[1160px] text-left text-xs">
            <thead class="sticky top-0 z-10 bg-gray-50/95 backdrop-blur-sm dark:bg-dark-800/95">
              <tr class="border-b border-gray-200 text-xs font-medium tracking-wider text-gray-500 dark:border-dark-700 dark:text-dark-400">
                <th class="w-11 min-w-[44px] px-3 py-3 text-center">
                  <input
                    type="checkbox"
                    :checked="allPageSelected"
                    :indeterminate="somePageSelected && !allPageSelected"
                    class="h-4 w-4 rounded border-gray-300 text-primary-600 focus:ring-primary-500 dark:border-dark-600 dark:bg-dark-800"
                    @change="togglePageSelect"
                  />
                </th>
                <th
                  class="min-w-[165px] cursor-pointer whitespace-nowrap px-3 py-3 text-left transition-colors hover:bg-gray-100 dark:hover:bg-dark-700"
                  @click="toggleSort('name')"
                >
                  <div class="flex items-center space-x-1">
                    <span>名称</span>
                    <span class="inline-flex h-5 w-4 flex-col items-center justify-center" aria-hidden="true">
                      <svg class="h-2.5 w-2.5" :class="sortIconClass('name', true)" fill="currentColor" viewBox="0 0 10 10"><path d="M5 2L1.5 6.5h7L5 2z" /></svg>
                      <svg class="-mt-0.5 h-2.5 w-2.5" :class="sortIconClass('name', false)" fill="currentColor" viewBox="0 0 10 10"><path d="M5 8L1.5 3.5h7L5 8z" /></svg>
                    </span>
                  </div>
                </th>
                <th class="min-w-[138px] whitespace-nowrap px-3 py-3 text-left">平台/类型</th>
                <th
                  class="cursor-pointer whitespace-nowrap px-3 py-3 text-left transition-colors hover:bg-gray-100 dark:hover:bg-dark-700"
                  @click="toggleSort('inflight')"
                >
                  <div class="flex items-center space-x-1">
                    <span>容量</span>
                    <span class="inline-flex h-5 w-4 flex-col items-center justify-center" aria-hidden="true">
                      <svg class="h-2.5 w-2.5" :class="sortIconClass('inflight', true)" fill="currentColor" viewBox="0 0 10 10"><path d="M5 2L1.5 6.5h7L5 2z" /></svg>
                      <svg class="-mt-0.5 h-2.5 w-2.5" :class="sortIconClass('inflight', false)" fill="currentColor" viewBox="0 0 10 10"><path d="M5 8L1.5 3.5h7L5 8z" /></svg>
                    </span>
                  </div>
                </th>
                <th
                  class="cursor-pointer whitespace-nowrap px-3 py-3 text-left transition-colors hover:bg-gray-100 dark:hover:bg-dark-700"
                  @click="toggleSort('status')"
                >
                  <div class="flex items-center space-x-1">
                    <span>状态</span>
                    <span class="inline-flex h-5 w-4 flex-col items-center justify-center" aria-hidden="true">
                      <svg class="h-2.5 w-2.5" :class="sortIconClass('status', true)" fill="currentColor" viewBox="0 0 10 10"><path d="M5 2L1.5 6.5h7L5 2z" /></svg>
                      <svg class="-mt-0.5 h-2.5 w-2.5" :class="sortIconClass('status', false)" fill="currentColor" viewBox="0 0 10 10"><path d="M5 8L1.5 3.5h7L5 8z" /></svg>
                    </span>
                  </div>
                </th>
                <th
                  class="cursor-pointer whitespace-nowrap px-3 py-3 text-left transition-colors hover:bg-gray-100 dark:hover:bg-dark-700"
                  @click="toggleSort('schedulable')"
                >
                  <div class="flex items-center space-x-1">
                    <span>调度</span>
                    <span class="inline-flex h-5 w-4 flex-col items-center justify-center" aria-hidden="true">
                      <svg class="h-2.5 w-2.5" :class="sortIconClass('schedulable', true)" fill="currentColor" viewBox="0 0 10 10"><path d="M5 2L1.5 6.5h7L5 2z" /></svg>
                      <svg class="-mt-0.5 h-2.5 w-2.5" :class="sortIconClass('schedulable', false)" fill="currentColor" viewBox="0 0 10 10"><path d="M5 8L1.5 3.5h7L5 8z" /></svg>
                    </span>
                  </div>
                </th>
                <th class="min-w-[168px] whitespace-nowrap px-3 py-3 text-left">性能 · 近60分钟</th>
                <th class="min-w-[96px] whitespace-nowrap px-3 py-3 text-left">代理/分组</th>
                <th class="min-w-[218px] whitespace-nowrap px-3 py-3 text-left">用量窗口</th>
                <th
                  class="cursor-pointer whitespace-nowrap px-3 py-3 text-left transition-colors hover:bg-gray-100 dark:hover:bg-dark-700"
                  @click="toggleSort('lastUsed')"
                >
                  <div class="flex items-center space-x-1">
                    <span>最近使用</span>
                    <span class="inline-flex h-5 w-4 flex-col items-center justify-center" aria-hidden="true">
                      <svg class="h-2.5 w-2.5" :class="sortIconClass('lastUsed', true)" fill="currentColor" viewBox="0 0 10 10"><path d="M5 2L1.5 6.5h7L5 2z" /></svg>
                      <svg class="-mt-0.5 h-2.5 w-2.5" :class="sortIconClass('lastUsed', false)" fill="currentColor" viewBox="0 0 10 10"><path d="M5 8L1.5 3.5h7L5 8z" /></svg>
                    </span>
                  </div>
                </th>
                <th
                  class="cursor-pointer whitespace-nowrap px-3 py-3 text-left transition-colors hover:bg-gray-100 dark:hover:bg-dark-700"
                  @click="toggleSort('created')"
                >
                  <div class="flex items-center space-x-1">
                    <span>创建时间</span>
                    <span class="inline-flex h-5 w-4 flex-col items-center justify-center" aria-hidden="true">
                      <svg class="h-2.5 w-2.5" :class="sortIconClass('created', true)" fill="currentColor" viewBox="0 0 10 10"><path d="M5 2L1.5 6.5h7L5 2z" /></svg>
                      <svg class="-mt-0.5 h-2.5 w-2.5" :class="sortIconClass('created', false)" fill="currentColor" viewBox="0 0 10 10"><path d="M5 8L1.5 3.5h7L5 8z" /></svg>
                    </span>
                  </div>
                </th>
                <th class="whitespace-nowrap px-3 py-3 text-left">操作</th>
              </tr>
            </thead>
            <tbody class="divide-y divide-gray-100 dark:divide-dark-800">
              <tr v-if="loading && !accounts.length">
                <td colspan="12" class="py-16 text-center text-sm text-gray-400">正在加载 WB 账号池...</td>
              </tr>
              <tr v-else-if="!pagedAccounts.length">
                <td colspan="12" class="py-16 text-center text-sm text-gray-400">没有符合条件的 WB 账号</td>
              </tr>

              <tr
                v-for="a in pagedAccounts"
                :key="a.uid"
                class="align-middle transition-colors hover:bg-gray-50/90 dark:hover:bg-dark-800/40"
                :class="selectedUids.has(a.uid) ? 'bg-primary-50/40 dark:bg-primary-950/20' : ''"
              >
                <!-- 1. Checkbox -->
                <td class="w-11 min-w-[44px] px-3 py-2.5 text-center">
                  <input
                    type="checkbox"
                    :checked="selectedUids.has(a.uid)"
                    class="h-4 w-4 rounded border-gray-300 text-primary-600 focus:ring-primary-500 dark:border-dark-600 dark:bg-dark-800"
                    @change="toggleSelectOne(a.uid)"
                  />
                </td>

                <!-- 2. 名称 (balanced 3-line stack) -->
                <td class="px-3 py-2.5">
                  <div class="space-y-0.5 leading-snug">
                    <div
                      class="truncate text-[11px] font-medium"
                      :class="
                        a.proxySlot
                          ? 'text-primary-600 dark:text-primary-400'
                          : 'text-emerald-600 dark:text-emerald-400'
                      "
                    >
                      {{ proxyLineOf(a) }}
                    </div>
                    <div class="truncate text-[13px] font-semibold text-gray-900 dark:text-white">
                      {{ a.nickname || a.uid.slice(0, 12) }}
                    </div>
                    <div class="truncate font-mono text-[10.5px] text-gray-400 dark:text-dark-400">
                      {{ a.uid.slice(0, 18) }}
                    </div>
                    <div
                      v-if="a.lastError && !a.ready"
                      class="max-w-[200px] truncate text-[10.5px] text-red-500"
                      :title="a.lastErrorDetail || a.lastError"
                    >
                      {{ a.lastError }}
                    </div>
                  </div>
                </td>

                <!-- 3. 平台 / 类型 -->
                <td class="px-3 py-2.5">
                  <div class="space-y-1.5">
                    <div class="flex flex-wrap items-center gap-1">
                      <span
                        class="inline-flex items-center gap-1 whitespace-nowrap rounded-md px-1.5 py-0.5 text-[10.5px] font-medium leading-none"
                        :class="
                          a.realm === 'cn'
                            ? 'bg-emerald-50 text-emerald-700 ring-1 ring-inset ring-emerald-200 dark:bg-emerald-900/30 dark:text-emerald-300 dark:ring-emerald-800/60'
                            : 'bg-sky-50 text-sky-700 ring-1 ring-inset ring-sky-200 dark:bg-sky-900/30 dark:text-sky-300 dark:ring-sky-800/60'
                        "
                      >
                        <Globe class="h-2.5 w-2.5" />
                        {{ a.realm === 'cn' ? 'WorkBuddy CN' : 'WorkBuddy Intl' }}
                      </span>
                      <span
                        class="inline-flex items-center whitespace-nowrap rounded-md bg-emerald-50 px-1.5 py-0.5 text-[10.5px] font-medium leading-none text-emerald-700 ring-1 ring-inset ring-emerald-200 dark:bg-emerald-900/30 dark:text-emerald-300 dark:ring-emerald-800/60"
                      >
                        {{ a.isApiKey ? 'APIKey' : 'OAuth' }}
                      </span>
                    </div>
                    <div class="flex flex-wrap items-center gap-1">
                      <span
                        class="whitespace-nowrap rounded-md bg-indigo-50 px-1.5 py-0.5 text-[10.5px] font-medium leading-none text-indigo-700 ring-1 ring-inset ring-indigo-200 dark:bg-indigo-900/30 dark:text-indigo-300 dark:ring-indigo-800/60"
                      >
                        {{ productLabel(a.product) }}
                      </span>
                      <span
                        class="inline-flex items-center whitespace-nowrap rounded-md px-1.5 py-0.5 text-[10.5px] font-medium leading-none ring-1 ring-inset"
                        :class="
                          isCheckedToday(a)
                            ? 'bg-teal-50 text-teal-700 ring-teal-200 dark:bg-teal-900/30 dark:text-teal-300 dark:ring-teal-800/60'
                            : 'bg-gray-50 text-gray-500 ring-gray-200 dark:bg-dark-800 dark:text-dark-400 dark:ring-dark-700'
                        "
                      >
                        {{ isCheckedToday(a) ? '已签到' : '待签到' }}
                      </span>
                      <span class="text-[10px] text-gray-400">· 权{{ a.weight || 1 }}</span>
                    </div>
                  </div>
                </td>

                <!-- 4. 容量 (per-account inflight / maxConcurrency, default 10) -->
                <td class="whitespace-nowrap px-3 py-2.5 text-left">
                  <span
                    class="inline-flex items-center gap-1 whitespace-nowrap rounded-md px-2 py-0.5 font-mono text-[11px] font-semibold"
                    :class="
                      inflightOf(a.uid) >= capacityOf(a)
                        ? 'bg-red-100 text-red-700 dark:bg-red-900/40 dark:text-red-300'
                        : inflightOf(a.uid) > 0
                          ? 'bg-amber-100 text-amber-800 dark:bg-amber-900/40 dark:text-amber-300'
                          : 'bg-gray-100 text-gray-600 dark:bg-dark-800 dark:text-gray-300'
                    "
                    title="当前该账号并发请求数 / 单号容量（点击编辑可修改）"
                  >
                    <Cpu class="h-3 w-3 shrink-0 opacity-70" />
                    <span>{{ inflightOf(a.uid) }} / {{ capacityOf(a) }}</span>
                  </span>
                </td>

                <!-- 5. 状态 -->
                <td class="whitespace-nowrap px-3 py-2.5 text-left">
                  <div class="flex flex-col items-start gap-0.5">
                    <span class="badge whitespace-nowrap" :class="accountStateOf(a).cls">
                      {{ accountStateOf(a).label }}
                    </span>
                    <span
                      v-if="modelCooldownSummary(a)"
                      class="text-[10px] leading-tight text-amber-600 dark:text-amber-400"
                      :title="modelCooldownTooltip(a)"
                    >
                      {{ modelCooldownSummary(a) }}
                    </span>
                  </div>
                </td>

                <!-- 6. 调度 (left-aligned to match th!) -->
                <td class="whitespace-nowrap px-3 py-2.5 text-left">
                  <button
                    type="button"
                    role="switch"
                    :aria-checked="Boolean(a.enabled)"
                    class="relative inline-flex h-5 w-10 flex-shrink-0 cursor-pointer rounded-full border-2 border-transparent transition-colors duration-200 ease-in-out focus:outline-none focus:ring-2 focus:ring-primary-500 focus:ring-offset-2 dark:focus:ring-offset-dark-800"
                    :class="a.enabled ? 'bg-primary-500 hover:bg-primary-600' : 'bg-gray-200 hover:bg-gray-300 dark:bg-dark-600 dark:hover:bg-dark-500'"
                    :title="a.enabled ? '点击停用调度' : '点击启用调度'"
                    @click="toggleEnabled(a)"
                  >
                    <span
                      class="pointer-events-none inline-block h-4 w-4 transform rounded-full bg-white shadow ring-0 transition duration-200 ease-in-out"
                      :class="a.enabled ? 'translate-x-5' : 'translate-x-0'"
                    />
                  </button>
                </td>

                <!-- 7. 性能 · 近60分钟 -->
                <td class="px-3 py-2.5 text-left" :title="liveSampledTime ? `统计截至 ${liveSampledTime}` : ''">
                  <div class="w-[164px] space-y-1 text-[11px] leading-snug">
                    <div class="flex items-center justify-between">
                      <span class="text-gray-400 dark:text-dark-400">TPS / 请求</span>
                      <span class="font-mono">
                        <span
                          class="font-semibold"
                          :class="
                            liveOf(a.uid)?.tps_avg != null
                              ? 'text-orange-500 dark:text-orange-400'
                              : 'text-gray-400'
                          "
                        >
                          {{ liveOf(a.uid)?.tps_avg != null ? `${liveOf(a.uid).tps_avg}t/s` : '未采集' }}
                        </span>
                        <span v-if="liveOf(a.uid)?.req_60m" class="ml-1 text-gray-500">
                          · {{ liveOf(a.uid).req_60m }}
                        </span>
                      </span>
                    </div>
                    <div class="flex items-center justify-between">
                      <span class="text-gray-400 dark:text-dark-400">首字 / 缓存</span>
                      <span class="font-mono">
                        <span class="font-semibold" :class="ttftColorClass(liveOf(a.uid)?.ttft_avg_ms)">
                          {{ fmtTtft(liveOf(a.uid)?.ttft_avg_ms) }}
                        </span>
                        <span
                          class="ml-1 font-semibold"
                          :class="
                            liveOf(a.uid)?.cache_hit_pct != null
                              ? liveOf(a.uid).cache_hit_pct >= 70
                                ? 'text-emerald-600 dark:text-emerald-400'
                                : 'text-orange-500'
                              : 'text-gray-400'
                          "
                        >
                          · {{ liveOf(a.uid)?.cache_hit_pct != null ? `${Number(liveOf(a.uid).cache_hit_pct).toFixed(0)}%` : '—' }}
                        </span>
                      </span>
                    </div>
                    <div class="flex items-center justify-between">
                      <span class="text-gray-400 dark:text-dark-400">上游错误率</span>
                      <span
                        class="font-mono font-semibold"
                        :class="
                          (liveOf(a.uid)?.error_rate || 0) > 5
                            ? 'text-red-500'
                            : 'text-emerald-600 dark:text-emerald-400'
                        "
                      >
                        {{ liveOf(a.uid)?.error_rate != null ? `${Number(liveOf(a.uid).error_rate).toFixed(1)}%` : '0.0%' }}
                        · 本进程
                      </span>
                    </div>
                  </div>
                </td>

                <!-- 8. 代理 / 备注组 -->
                <td class="px-3 py-2.5 text-left">
                  <div class="flex flex-wrap items-center gap-1">
                    <span
                      v-if="a.proxySlot"
                      class="inline-flex items-center gap-1 whitespace-nowrap rounded-md bg-emerald-50 px-2 py-0.5 text-[11px] font-medium text-emerald-700 ring-1 ring-inset ring-emerald-200 dark:bg-emerald-900/30 dark:text-emerald-300 dark:ring-emerald-800/60"
                    >
                      <Network class="h-3 w-3" /> {{ a.proxySlot }}
                    </span>
                    <span
                      v-else
                      class="inline-flex items-center whitespace-nowrap rounded-md bg-gray-100 px-2 py-0.5 text-[11px] text-gray-500 dark:bg-dark-800 dark:text-dark-400"
                    >
                      直连
                    </span>
                    <span
                      v-if="a.note"
                      class="inline-flex items-center whitespace-nowrap rounded-md bg-primary-50 px-2 py-0.5 text-[11px] font-medium text-primary-700 ring-1 ring-inset ring-primary-200 dark:bg-primary-900/30 dark:text-primary-300 dark:ring-primary-800/60"
                    >
                      {{ a.note }}
                    </span>
                  </div>
                </td>

                <!-- 9. 用量窗口 / 积分 -->
                <td class="px-3 py-2.5 text-left">
                  <div class="w-[214px] space-y-1.5 text-[11px] leading-snug">
                    <div class="flex items-center gap-1.5">
                      <span class="shrink-0 whitespace-nowrap rounded bg-indigo-50 px-1.5 py-0.5 font-mono text-[10px] font-semibold leading-none text-indigo-600 dark:bg-indigo-900/30 dark:text-indigo-300">
                        积分
                      </span>
                      <div class="h-1.5 flex-1 overflow-hidden rounded-full bg-gray-200 dark:bg-dark-700">
                        <div
                          class="h-full rounded-full transition-all"
                          :class="creditBarColor(a)"
                          :style="{ width: creditRemainPct(a) + '%' }"
                        />
                      </div>
                      <span class="shrink-0 font-mono text-[10.5px] text-gray-600 dark:text-gray-300">
                        {{ a.credits?.remain != null ? `${Number(a.credits.remain).toFixed(0)}/${Number(a.credits.size || 0).toFixed(0)}` : '—' }}
                      </span>
                    </div>

                    <div class="flex items-center gap-1.5 font-mono text-[10px] text-gray-500 dark:text-dark-400">
                      <span class="shrink-0 whitespace-nowrap rounded bg-gray-100 px-1.5 py-0.5 leading-none text-gray-700 dark:bg-dark-800 dark:text-gray-300">
                        5h {{ liveOf(a.uid)?.req_5h || 0 }}r · {{ fmtCompact(liveOf(a.uid)?.tok_5h || 0) }}
                      </span>
                      <span class="shrink-0 whitespace-nowrap rounded bg-emerald-50 px-1.5 py-0.5 leading-none text-emerald-700 dark:bg-emerald-900/30 dark:text-emerald-300">
                        24h {{ liveOf(a.uid)?.req_24h || 0 }}r · {{ fmtCompact(liveOf(a.uid)?.tok_24h || 0) }}
                      </span>
                    </div>

                    <div class="flex flex-wrap items-center gap-2 text-[10.5px]">
                      <button
                        type="button"
                        class="inline-flex items-center gap-0.5 font-medium text-blue-600 hover:underline dark:text-blue-400"
                        :disabled="rowBusy === a.uid"
                        @click="refreshCreditsOne(a.uid)"
                      >
                        <RefreshCw class="h-2.5 w-2.5" /> 查积分
                      </button>
                      <button
                        type="button"
                        class="inline-flex items-center gap-0.5 font-medium text-indigo-600 hover:underline dark:text-indigo-400"
                        :disabled="rowBusy === a.uid"
                        @click="checkinOne(a.uid)"
                      >
                        <Sparkles class="h-2.5 w-2.5" /> 签到
                      </button>
                      <button
                        type="button"
                        class="inline-flex items-center gap-0.5 font-medium text-amber-600 hover:underline dark:text-amber-400"
                        :disabled="rowBusy === a.uid"
                        @click="refreshOne(a.uid)"
                      >
                        <KeyRound class="h-2.5 w-2.5" /> 续期
                      </button>
                      <button
                        type="button"
                        class="inline-flex items-center gap-0.5 font-medium text-emerald-600 hover:underline dark:text-emerald-400"
                        :disabled="rowBusy === a.uid"
                        @click="testOne(a.uid)"
                      >
                        <CheckCircle2 class="h-2.5 w-2.5" /> 测活
                      </button>
                    </div>
                  </div>
                </td>

                <!-- 10. 最近使用 -->
                <td class="whitespace-nowrap px-3 py-2.5 text-left text-gray-600 dark:text-gray-300">
                  {{ fmtRelative(liveOf(a.uid)?.last_at) }}
                </td>

                <!-- 11. 创建 / 到期时间 (handle both epoch float & formatted date string cleanly) -->
                <td class="whitespace-nowrap px-3 py-2.5 text-left font-mono text-[10.5px] leading-snug text-gray-500 dark:text-dark-400">
                  <div>{{ fmtAddedAt(a.addedAt) }}</div>
                  <div class="text-[10px] text-gray-400">凭证: {{ a.expiresIn || '有效' }}</div>
                </td>

                <!-- 12. 操作 (left-aligned to match th!) -->
                <td class="whitespace-nowrap px-3 py-2.5 text-left">
                  <div class="inline-flex items-center gap-3 text-[11px]">
                    <button
                      type="button"
                      class="inline-flex flex-col items-center gap-0.5 text-gray-600 hover:text-primary-600 dark:text-gray-300 dark:hover:text-primary-400"
                      @click="openEditModal(a)"
                    >
                      <Pencil class="h-3.5 w-3.5" />
                      <span>编辑</span>
                    </button>
                    <button
                      type="button"
                      class="inline-flex flex-col items-center gap-0.5 text-gray-600 hover:text-red-600 dark:text-gray-300 dark:hover:text-red-400"
                      @click="deleteOne(a)"
                    >
                      <Trash2 class="h-3.5 w-3.5" />
                      <span>删除</span>
                    </button>
                    <button
                      type="button"
                      class="inline-flex flex-col items-center gap-0.5 text-gray-600 hover:text-primary-600 dark:text-gray-300 dark:hover:text-primary-400"
                      :class="identityMenu.open && identityMenu.account?.uid === a.uid ? 'text-primary-600 dark:text-primary-400' : ''"
                      @click.stop="openIdentityMenu(a, $event)"
                      title="选择出站客户端身份"
                    >
                      <MoreHorizontal class="h-3.5 w-3.5" />
                      <span>身份</span>
                    </button>
                  </div>
                </td>
              </tr>
            </tbody>
          </table>
        </div>

      </div>

      <!-- Sub2API Bottom Pagination Bar (fixed outside table card, matching Sub2API TablePageLayout!) -->
      <div
        v-if="filteredAccounts.length > 0"
        class="flex flex-shrink-0 flex-wrap items-center justify-between gap-3 rounded-2xl border border-gray-100 bg-white px-5 py-3 text-xs text-gray-500 shadow-card dark:border-dark-700/60 dark:bg-dark-800/70 dark:text-dark-400"
      >
          <div class="flex items-center gap-3">
            <span>
              显示 {{ pageStartIndex }} 至 {{ pageEndIndex }} 共 {{ filteredAccounts.length }} 条结果
            </span>
            <div class="flex items-center gap-1.5">
              <span>每页:</span>
              <div class="w-[84px]">
                <BaseSelect
                  v-model="pageSize"
                  :options="pageSizeOptions"
                  :searchable="false"
                  size="sm"
                  @change="page = 1"
                />
              </div>
            </div>
          </div>
          <div class="flex items-center gap-1">
            <button
              type="button"
              class="rounded-lg border border-gray-200 px-2.5 py-1 hover:bg-gray-50 disabled:opacity-40 dark:border-dark-600 dark:hover:bg-dark-700"
              :disabled="page <= 1"
              @click="page--"
            >
              ‹
            </button>
            <button
              v-for="p in pageNumbers"
              :key="p"
              type="button"
              class="min-w-[30px] rounded-lg border px-2 py-1 font-medium transition-colors"
              :class="
                p === page
                  ? 'border-primary-500 bg-primary-50 text-primary-700 dark:bg-primary-900/30 dark:text-primary-300'
                  : 'border-gray-200 text-gray-600 hover:bg-gray-50 dark:border-dark-600 dark:text-gray-300 dark:hover:bg-dark-700'
              "
              @click="page = p"
            >
              {{ p }}
            </button>
            <button
              type="button"
              class="rounded-lg border border-gray-200 px-2.5 py-1 hover:bg-gray-50 disabled:opacity-40 dark:border-dark-600 dark:hover:bg-dark-700"
              :disabled="page >= totalPages"
              @click="page++"
            >
              ›
            </button>
          </div>
      </div>
    </div>

    <!-- Popover: Choose Outbound Client Identity directly (WorkBuddy / VSCode / CLI) -->
    <Teleport to="body">
      <div
        v-if="identityMenu.open && identityMenu.account"
        class="wb-identity-popover fixed z-[9999] w-48 overflow-hidden rounded-xl border border-gray-200 bg-white py-1 shadow-lg shadow-black/10 dark:border-dark-700 dark:bg-dark-800 dark:shadow-black/35"
        :style="identityMenu.style"
        @click.stop
      >
        <div class="border-b border-gray-100 px-3 py-1.5 text-[11px] font-medium text-gray-400 dark:border-dark-700">
          选择出站身份
        </div>
        <button
          v-for="opt in productOptions"
          :key="opt.value"
          type="button"
          class="flex w-full items-center justify-between px-3.5 py-2 text-left text-xs transition-colors hover:bg-gray-50 dark:hover:bg-dark-700"
          :class="
            (identityMenu.account.product || 'workbuddy') === opt.value
              ? 'bg-primary-50/70 font-semibold text-primary-700 dark:bg-primary-900/25 dark:text-primary-300'
              : 'text-gray-700 dark:text-gray-200'
          "
          @click="selectAccountProduct(identityMenu.account, opt.value)"
        >
          <span>{{ opt.label }}</span>
          <Check
            v-if="(identityMenu.account.product || 'workbuddy') === opt.value"
            class="h-3.5 w-3.5 shrink-0 text-primary-500"
          />
        </button>
      </div>
    </Teleport>

    <!-- Modal: Single Account Edit -->
    <div v-if="editModal.open" class="modal-overlay" @click.self="editModal.open = false">
      <div class="modal-content max-w-md">
        <div class="modal-header">
          <h3 class="modal-title">编辑 WB 账号配置</h3>
          <button type="button" class="text-gray-400 hover:text-gray-600" @click="editModal.open = false">
            <X class="h-5 w-5" />
          </button>
        </div>
        <div class="modal-body space-y-3.5 text-sm">
          <div class="rounded-xl bg-gray-50 px-3 py-2 text-xs dark:bg-dark-900/60">
            <div class="font-semibold text-gray-800 dark:text-gray-200">{{ editModal.nickname }}</div>
            <div class="font-mono text-gray-400">{{ editModal.uid }}</div>
          </div>
          <div>
            <label class="input-label">备注 / 分组标签</label>
            <input v-model="editModal.note" type="text" class="input text-sm" placeholder="例如：主池 / 住宅IP组" />
          </div>
          <div>
            <label class="input-label">绑定代理出口</label>
            <BaseSelect v-model="editModal.proxySlot" :options="proxyEditOptions" :searchable="true" />
          </div>
          <div class="grid grid-cols-2 gap-3 sm:grid-cols-4">
            <div>
              <label class="input-label">出站客户端身份</label>
              <BaseSelect v-model="editModal.product" :options="productOptions" :searchable="false" />
            </div>
            <div>
              <label class="input-label">单号容量 (并发)</label>
              <input v-model.number="editModal.maxConcurrency" type="number" min="1" max="200" class="input text-sm" />
            </div>
            <div>
              <label class="input-label">调度权重</label>
              <input v-model.number="editModal.weight" type="number" min="1" max="100" class="input text-sm" />
            </div>
            <div>
              <label class="input-label" title="留空=继承全局保留积分；填 0=允许耗尽至 0；正整数=自定义留底值">保留积分覆盖</label>
              <input
                v-model="editModal.reserveCreditsOverride"
                type="number"
                min="0"
                max="1000000"
                placeholder="跟随全局"
                class="input text-sm"
              />
            </div>
          </div>
          <div class="flex items-center gap-6 pt-1 text-xs">
            <label class="flex cursor-pointer items-center gap-2">
              <input v-model="editModal.enabled" type="checkbox" class="rounded text-primary-600" />
              参与对话调度
            </label>
            <label class="flex cursor-pointer items-center gap-2">
              <input v-model="editModal.tasksEnabled" type="checkbox" class="rounded text-primary-600" />
              参与定时签到 / 活跃任务
            </label>
          </div>
        </div>
        <div class="modal-footer">
          <button type="button" class="btn btn-secondary btn-sm" @click="editModal.open = false">取消</button>
          <button type="button" class="btn btn-primary btn-sm" :disabled="editModal.saving" @click="saveSingleEdit">
            {{ editModal.saving ? '保存中...' : '保存修改' }}
          </button>
        </div>
      </div>
    </div>

    <!-- Modal: Bulk Edit (Sub2API batch edit modal) -->
    <div v-if="bulkModal.open" class="modal-overlay" @click.self="bulkModal.open = false">
      <div class="modal-content max-w-md">
        <div class="modal-header">
          <h3 class="modal-title">批量编辑 {{ bulkModal.uids.length }} 个 WB 账号</h3>
          <button type="button" class="text-gray-400 hover:text-gray-600" @click="bulkModal.open = false">
            <X class="h-5 w-5" />
          </button>
        </div>
        <div class="modal-body space-y-3.5 text-sm">
          <p class="text-xs text-gray-500 dark:text-dark-400">
            只修改勾选启用的字段，未勾选的字段保持原值不变。
          </p>
          <div class="space-y-2 rounded-xl border border-gray-200 p-3 dark:border-dark-700">
            <label class="flex items-center gap-2 text-xs font-medium">
              <input v-model="bulkModal.applyEnabled" type="checkbox" class="rounded text-primary-600" />
              修改启用状态
            </label>
            <BaseSelect
              v-if="bulkModal.applyEnabled"
              v-model="bulkModal.enabled"
              :options="[
                { value: true, label: '全部启用' },
                { value: false, label: '全部停用' }
              ]"
              :searchable="false"
              size="sm"
            />
          </div>
          <div class="space-y-2 rounded-xl border border-gray-200 p-3 dark:border-dark-700">
            <label class="flex items-center gap-2 text-xs font-medium">
              <input v-model="bulkModal.applyProxy" type="checkbox" class="rounded text-primary-600" />
              统一修改代理槽
            </label>
            <BaseSelect
              v-if="bulkModal.applyProxy"
              v-model="bulkModal.proxySlot"
              :options="proxyEditOptions"
              :searchable="true"
              size="sm"
            />
          </div>
          <div class="space-y-2 rounded-xl border border-gray-200 p-3 dark:border-dark-700">
            <label class="flex items-center gap-2 text-xs font-medium">
              <input v-model="bulkModal.applyProduct" type="checkbox" class="rounded text-primary-600" />
              统一修改出站身份
            </label>
            <BaseSelect
              v-if="bulkModal.applyProduct"
              v-model="bulkModal.product"
              :options="productOptions"
              :searchable="false"
              size="sm"
            />
          </div>
          <div class="space-y-2 rounded-xl border border-gray-200 p-3 dark:border-dark-700">
            <label class="flex items-center gap-2 text-xs font-medium">
              <input v-model="bulkModal.applyMaxConc" type="checkbox" class="rounded text-primary-600" />
              统一修改单号容量（默认 10）
            </label>
            <input
              v-if="bulkModal.applyMaxConc"
              v-model.number="bulkModal.maxConcurrency"
              type="number"
              min="1"
              max="200"
              class="input py-1.5 text-xs"
            />
          </div>
          <div class="space-y-2 rounded-xl border border-gray-200 p-3 dark:border-dark-700">
            <label class="flex items-center gap-2 text-xs font-medium">
              <input v-model="bulkModal.applyNote" type="checkbox" class="rounded text-primary-600" />
              统一修改备注组标签
            </label>
            <input v-if="bulkModal.applyNote" v-model="bulkModal.note" type="text" class="input py-1.5 text-xs" placeholder="例如：批次A" />
          </div>
        </div>
        <div class="modal-footer">
          <button type="button" class="btn btn-secondary btn-sm" @click="bulkModal.open = false">取消</button>
          <button type="button" class="btn btn-primary btn-sm" :disabled="bulkModal.saving" @click="commitBulkEdit">
            {{ bulkModal.saving ? `执行中 (${bulkModal.done}/${bulkModal.uids.length})...` : '应用批量修改' }}
          </button>
        </div>
      </div>
    </div>

    <!-- Modal: File Import (.json / .zip / .rar) -->
    <div v-if="importModal.open" class="modal-overlay" @click.self="importModal.open = false">
      <div class="modal-content max-w-xl">
        <div class="modal-header">
          <h3 class="modal-title">一键导入 WB 账号（.json / .zip / .rar）</h3>
          <button type="button" class="text-gray-400 hover:text-gray-600" @click="importModal.open = false">
            <X class="h-5 w-5" />
          </button>
        </div>
        <div class="modal-body space-y-4">
          <p class="text-xs text-gray-500 dark:text-dark-400">
            支持单/多选 <code>.json</code>，以及直接上传 <code>.zip</code> / <code>.rar</code>（RAR4/RAR5）压缩包热导入，无需重启容器。
          </p>
          <div
            class="cursor-pointer rounded-2xl border-2 border-dashed border-gray-300 bg-gray-50 p-6 text-center transition-colors hover:border-primary-500 hover:bg-primary-50/40 dark:border-dark-600 dark:bg-dark-900/50"
            @click="fileInputRef?.click()"
            @dragover.prevent
            @drop.prevent="onDropFiles"
          >
            <Upload class="mx-auto mb-2 h-8 w-8 text-primary-500" />
            <p class="text-sm font-medium text-gray-800 dark:text-gray-200">
              点击选择或拖入 .json / .zip / .rar 文件
            </p>
            <p class="mt-1 text-xs text-gray-400">支持一次多选 · 单次上限 32 MB</p>
            <input
              ref="fileInputRef"
              type="file"
              multiple
              accept=".json,.zip,.rar"
              class="hidden"
              @change="onPickFiles"
            />
          </div>
          <div v-if="importModal.loading" class="py-3 text-center text-xs text-gray-500">正在解析预检文件...</div>
          <div
            v-else-if="importModal.error"
            class="rounded-xl bg-red-50 p-3 text-xs text-red-600 dark:bg-red-900/25 dark:text-red-300"
          >
            {{ importModal.error }}
          </div>
          <div
            v-else-if="importModal.preview"
            class="rounded-xl border border-gray-200 bg-gray-50 p-4 text-xs dark:border-dark-700 dark:bg-dark-900/50"
          >
            <div class="mb-2 font-medium text-gray-700 dark:text-gray-200">
              来源：{{ importModal.label }} · 解析出 {{ importModal.preview.count || 0 }} 条账号
            </div>
            <div class="grid grid-cols-4 gap-2 text-center">
              <div class="rounded-lg bg-white p-2 dark:bg-dark-800">
                <div class="font-mono text-base font-bold text-emerald-600">
                  {{ importModal.preview.result?.added?.length || 0 }}
                </div>
                <div class="text-gray-400">新增</div>
              </div>
              <div class="rounded-lg bg-white p-2 dark:bg-dark-800">
                <div class="font-mono text-base font-bold text-primary-600">
                  {{ importModal.preview.result?.updated?.length || 0 }}
                </div>
                <div class="text-gray-400">覆盖</div>
              </div>
              <div class="rounded-lg bg-white p-2 dark:bg-dark-800">
                <div class="font-mono text-base font-bold text-gray-600 dark:text-gray-300">
                  {{ importModal.preview.result?.skipped?.length || 0 }}
                </div>
                <div class="text-gray-400">跳过</div>
              </div>
              <div class="rounded-lg bg-white p-2 dark:bg-dark-800">
                <div class="font-mono text-base font-bold text-amber-600">
                  {{ importModal.preview.result?.invalid?.length || 0 }}
                </div>
                <div class="text-gray-400">无效</div>
              </div>
            </div>
          </div>
          <div class="flex flex-wrap gap-4 pt-1 text-xs text-gray-700 dark:text-gray-300">
            <label class="flex cursor-pointer items-center gap-2">
              <input v-model="importModal.autoProxy" type="checkbox" class="rounded text-primary-600" />
              新号自动循环分配代理槽
            </label>
            <label class="flex cursor-pointer items-center gap-2">
              <input
                v-model="importModal.overwrite"
                type="checkbox"
                class="rounded text-primary-600"
                @change="rerunImportPreview"
              />
              覆盖同 UID 账号
            </label>
          </div>
        </div>
        <div class="modal-footer">
          <button type="button" class="btn btn-secondary btn-sm" @click="importModal.open = false">取消</button>
          <button
            type="button"
            class="btn btn-primary btn-sm"
            :disabled="!canCommitImport || importModal.committing"
            @click="commitFileImport"
          >
            {{ importModal.committing ? '导入中...' : `确认导入 (${importCommitCount})` }}
          </button>
        </div>
      </div>
    </div>

    <!-- Modal: OAuth Login -->
    <div v-if="oauthModal.open" class="modal-overlay" @click.self="closeOAuthModal">
      <div class="modal-content max-w-md">
        <div class="modal-header">
          <h3 class="modal-title">OAuth 扫码添加 WB 账号</h3>
          <button type="button" class="text-gray-400 hover:text-gray-600" @click="closeOAuthModal">
            <X class="h-5 w-5" />
          </button>
        </div>
        <div class="modal-body space-y-4">
          <div>
            <label class="input-label">选择区域</label>
            <div class="grid grid-cols-2 gap-2">
              <button
                type="button"
                class="rounded-xl border px-3 py-2 text-sm font-medium"
                :class="
                  oauthModal.realm === 'cn'
                    ? 'border-primary-500 bg-primary-50 text-primary-700 dark:bg-primary-900/30 dark:text-primary-300'
                    : 'border-gray-200 dark:border-dark-600'
                "
                @click="oauthModal.realm = 'cn'"
              >
                国内版 CN
              </button>
              <button
                type="button"
                class="rounded-xl border px-3 py-2 text-sm font-medium"
                :class="
                  oauthModal.realm === 'intl'
                    ? 'border-primary-500 bg-primary-50 text-primary-700 dark:bg-primary-900/30 dark:text-primary-300'
                    : 'border-gray-200 dark:border-dark-600'
                "
                @click="oauthModal.realm = 'intl'"
              >
                国际版 Intl
              </button>
            </div>
          </div>
          <div>
            <label class="input-label">绑定代理槽</label>
            <BaseSelect v-model="oauthModal.proxySlot" :options="oauthProxyOptions" :searchable="true" />
          </div>
          <div
            v-if="oauthModal.authUrl"
            class="rounded-xl border border-primary-200 bg-primary-50/60 p-4 dark:border-primary-800 dark:bg-primary-900/20"
          >
            <p class="mb-2 text-xs font-semibold text-primary-700 dark:text-primary-300">
              请在浏览器打开下方链接完成登录（正在自动轮询结果...）
            </p>
            <a
              :href="oauthModal.authUrl"
              target="_blank"
              rel="noopener noreferrer"
              class="block break-all font-mono text-xs text-primary-600 underline dark:text-primary-400"
            >
              {{ oauthModal.authUrl }}
            </a>
          </div>
          <p v-if="oauthModal.statusText" class="text-xs text-gray-500 dark:text-dark-400">
            {{ oauthModal.statusText }}
          </p>
        </div>
        <div class="modal-footer">
          <button type="button" class="btn btn-secondary btn-sm" @click="closeOAuthModal">关闭</button>
          <button
            v-if="!oauthModal.state"
            type="button"
            class="btn btn-primary btn-sm"
            :disabled="oauthModal.starting"
            @click="startOAuthLogin"
          >
            {{ oauthModal.starting ? '生成链接中...' : '生成登录链接' }}
          </button>
        </div>
      </div>
    </div>

    <!-- Modal: Static API Key -->
    <div v-if="apiKeyModal.open" class="modal-overlay" @click.self="apiKeyModal.open = false">
      <div class="modal-content max-w-md">
        <div class="modal-header">
          <h3 class="modal-title">添加静态 API Key 账号</h3>
          <button type="button" class="text-gray-400 hover:text-gray-600" @click="apiKeyModal.open = false">
            <X class="h-5 w-5" />
          </button>
        </div>
        <div class="modal-body space-y-3">
          <div>
            <label class="input-label">API Key（ck_ / pt_ 开头）</label>
            <input v-model="apiKeyModal.key" type="password" class="input font-mono text-sm" placeholder="ck_xxxx.yyyy" />
          </div>
          <div>
            <label class="input-label">备注名（可选）</label>
            <input v-model="apiKeyModal.nickname" type="text" class="input text-sm" placeholder="例如：企业号-1" />
          </div>
          <p v-if="apiKeyModal.error" class="text-xs text-red-500">{{ apiKeyModal.error }}</p>
        </div>
        <div class="modal-footer">
          <button type="button" class="btn btn-secondary btn-sm" @click="apiKeyModal.open = false">取消</button>
          <button
            type="button"
            class="btn btn-primary btn-sm"
            :disabled="apiKeyModal.saving"
            @click="commitApiKey"
          >
            {{ apiKeyModal.saving ? '验证中...' : '验证并添加' }}
          </button>
        </div>
      </div>
    </div>
  </AppLayout>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, reactive, ref } from 'vue'
import { useRouter } from 'vue-router'
import {
  Search,
  Upload,
  Plus,
  KeyRound,
  Sparkles,
  Network,
  MoreHorizontal,
  Coins,
  RefreshCw,
  CheckCircle2,
  Download,
  Trash2,
  Pencil,
  Globe,
  Cpu,
  ChevronDown,
  Check,
  X
} from 'lucide-vue-next'
import AppLayout from '@/components/layout/AppLayout.vue'
import BaseSelect from '@/components/common/BaseSelect.vue'
import { apiGet, apiPost, apiUpload, fmtCompact } from '@/api/client'
import {
  type AccountStatusFilter,
  accountBadgeOf,
  countAccountStatuses,
  matchesStatusFilter,
  modelCooldownSummary,
  modelCooldownTooltip,
  primaryStatusRank
} from '@/utils/accountStatus'
import { useAppStore } from '@/stores/app'

const router = useRouter()
const app = useAppStore()

const creditsAutoBadge = computed(() => {
  const cfg = app.health?.credits_auto_refresh
  const mins = Number(cfg?.interval_minutes ?? 5)
  const afterChat = cfg?.after_chat !== false
  const lastRun = cfg?.last_run || ''
  const active = mins > 0 || afterChat
  let label = '自动刷额度 关'
  if (mins > 0 && afterChat) label = `自动刷额度 ${mins}m`
  else if (mins > 0) label = `定时刷额度 ${mins}m`
  else if (afterChat) label = '用后自动刷额度'
  const parts: string[] = []
  if (mins > 0) parts.push(`每 ${mins} 分钟后台巡检`)
  if (afterChat) parts.push('对话完成后自动同步')
  const modeStr = parts.length ? parts.join(' + ') : '已关闭'
  const title = `额度自动刷新：${modeStr}${lastRun ? ' | 上次自动更新: ' + lastRun : ''}（点击前往设置）`
  return { active, label, title }
})
const loading = ref(false)
const refreshing = ref(false)
const busyAction = ref('')
const rowBusy = ref('')
const accounts = ref<any[]>(app.cachedAccounts)
const proxySlots = ref<any[]>(app.cachedProxySlots.filter((s: any) => s.enabled !== false))
const liveMap = ref<Record<string, any>>({})
const inflightMap = ref<Record<string, number>>({})
const accountMaxConcurrent = ref(0)
const liveSampledTime = ref('')

const search = ref('')
const realmFilter = ref<'cn' | 'intl' | 'all'>('cn')
const proxyFilter = ref('')
const statusFilter = ref<AccountStatusFilter>('all')
const sortKey = ref<'default' | 'name' | 'inflight' | 'status' | 'schedulable' | 'lastUsed' | 'created'>('default')
const sortAsc = ref(false)
const page = ref(1)
const pageSize = ref(50)
const selectedUids = ref<Set<string>>(new Set())

const moreMenuOpen = ref(false)
const moreMenuRef = ref<HTMLElement | null>(null)
const fileInputRef = ref<HTMLInputElement | null>(null)
const activeJob = ref<any>(null)
let liveTimer: number | null = null
let inflightTimer: number | null = null
let jobPollTimer: number | null = null

const maxConcurrentCap = computed(() => (accountMaxConcurrent.value > 0 ? accountMaxConcurrent.value : 50))
const proxySlotById = computed(() => {
  const m: Record<string, any> = {}
  for (const s of proxySlots.value) m[s.id] = s
  return m
})

const todayPrefix = () => {
  const d = new Date()
  const p = (n: number) => String(n).padStart(2, '0')
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())}`
}

function liveOf(uid: string) {
  return liveMap.value[uid] || null
}

function inflightOf(uid: string): number {
  return Number(inflightMap.value[uid] || 0)
}

function capacityOf(a: any): number {
  const perAcct = Number(a?.maxConcurrency || 10)
  const globalCap = Number(accountMaxConcurrent.value || 0)
  if (globalCap > 0 && globalCap < perAcct) return globalCap
  return perAcct > 0 ? perAcct : 10
}

function isCheckedToday(a: any): boolean {
  return String(a.lastCheckin || '').startsWith(todayPrefix())
}



function productLabel(prod?: string): string {
  if (prod === 'vscode') return 'VSCode'
  if (prod === 'cli') return 'CLI'
  return 'WorkBuddy'
}

function proxyLineOf(a: any): string {
  if (!a.proxySlot) return '未绑定: 直连出口'
  const slot = proxySlotById.value[a.proxySlot]
  if (slot?.ip) return `已绑定: ${a.proxySlot} / ${slot.ip}`
  return `已绑定: ${a.proxySlot}`
}

function accountStateOf(a: any) {
  return accountBadgeOf(a)
}

function creditRemainPct(a: any): number {
  const rem = Number(a.credits?.remain ?? 0)
  const sz = Number(a.credits?.size ?? 0)
  if (!sz || sz <= 0) return 0
  return Math.max(0, Math.min(100, Math.round((rem / sz) * 100)))
}

function creditBarColor(a: any): string {
  const pct = creditRemainPct(a)
  if (pct <= 15) return 'bg-red-500'
  if (pct <= 40) return 'bg-amber-500'
  return 'bg-emerald-500'
}

function fmtTtft(ms?: number | null): string {
  if (ms == null) return '未采集'
  return ms >= 1000 ? `${(ms / 1000).toFixed(2)}s` : `${Math.round(ms)}ms`
}

function ttftColorClass(ms?: number | null): string {
  if (ms == null) return 'text-gray-400'
  if (ms <= 3000) return 'text-emerald-600 dark:text-emerald-400'
  if (ms <= 8000) return 'text-orange-500 dark:text-orange-400'
  return 'text-red-500 dark:text-red-400'
}

function fmtRelative(epochSec?: number): string {
  if (!epochSec || epochSec <= 0) return '—'
  const diff = Math.max(0, Math.floor(Date.now() / 1000 - epochSec))
  if (diff < 60) return '刚刚'
  if (diff < 3600) return `${Math.floor(diff / 60)}分钟前`
  if (diff < 86400) return `${Math.floor(diff / 3600)}小时前`
  return `${Math.floor(diff / 86400)}天前`
}

function fmtAddedAt(val: any): string {
  if (!val) return '—'
  if (typeof val === 'number' || /^\d+(\.\d+)?$/.test(String(val))) {
    const n = Number(val)
    if (!Number.isFinite(n) || n <= 0) return '—'
    const d = new Date(n > 1e12 ? n : n * 1000)
    const p = (x: number) => String(x).padStart(2, '0')
    return `${d.getFullYear()}/${p(d.getMonth() + 1)}/${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}`
  }
  return String(val).replace(/-/g, '/').slice(0, 16)
}

const realmCounts = computed(() => {
  let cn = 0, intl = 0
  for (const a of accounts.value) {
    if (a.realm === 'cn') cn++
    else intl++
  }
  return { cn, intl }
})

const realmAccounts = computed(() => {
  if (realmFilter.value === 'all') return accounts.value
  return accounts.value.filter((a) => a.realm === realmFilter.value)
})

const statusPills = computed(() => {
  const c = countAccountStatuses(realmAccounts.value)
  const items: Array<{
    key: AccountStatusFilter
    label: string
    count: number
    dividerBefore?: boolean
    groupLabel?: string
  }> = [
    { key: 'all', label: '全部状态', count: c.total },
    { key: 'ready', label: '正常可用', count: c.ready },
    { key: 'balance', label: '额度冷却', count: c.balance },
    { key: 'cooldown', label: '限流冷却', count: c.cooldown },
    { key: 'restricted', label: '403冷却', count: c.restricted },
    { key: 'breaker', label: '熔断冷却', count: c.breaker },
    { key: 'revoked', label: '凭证失效', count: c.revoked },
    { key: 'disabled', label: '已停用', count: c.disabled }
  ]
  if (c.other > 0) {
    items.push({ key: 'other', label: '其他异常', count: c.other })
  }
  items.push(
    {
      key: 'modelCooldown',
      label: '部分模型冷却',
      count: c.modelCooldown,
      dividerBefore: true,
      groupLabel: '附加筛选'
    },
    { key: 'low', label: '低积分(<20)', count: c.low }
  )
  return items
})

const realmOptions = computed(() => [
  { value: 'cn', label: `国内版 (${realmCounts.value.cn})` },
  { value: 'intl', label: `国际版 (${realmCounts.value.intl})` },
  { value: 'all', label: `全部区域 (${accounts.value.length})` }
])

const statusOptions = computed(() =>
  statusPills.value.map((p) => ({
    value: p.key,
    label: `${p.label} (${p.count})`,
    dividerBefore: p.dividerBefore,
    groupLabel: p.groupLabel
  }))
)

const proxyFilterOptions = computed(() => [
  { value: '', label: '全部代理' },
  { value: '__direct__', label: '未绑定（直连）' },
  ...proxySlots.value.map((s: any) => ({
    value: s.id,
    label: s.name ? `${s.id} · ${s.name}` : s.ip ? `${s.id} · ${s.ip}` : s.id
  }))
])

const proxyEditOptions = computed(() => [
  { value: '', label: '直连（不走代理）' },
  ...proxySlots.value.map((s: any) => ({
    value: s.id,
    label: s.ip ? `${s.id} · ${s.ip}` : s.name ? `${s.id} (${s.name})` : s.id
  }))
])

const oauthProxyOptions = computed(() => [
  { value: 'auto', label: '自动循环分配代理槽（推荐）' },
  ...proxyEditOptions.value
])

const productOptions = [
  { value: 'workbuddy', label: 'WorkBuddy (WB)' },
  { value: 'vscode', label: 'CodeBuddy (VSC)' },
  { value: 'cli', label: 'CodeBuddy CLI' }
]

const pageSizeOptions = [
  { value: 30, label: '30' },
  { value: 50, label: '50' },
  { value: 100, label: '100' },
  { value: 99999, label: '全部' }
]

const filteredAccounts = computed(() => {
  const q = search.value.trim().toLowerCase()
  const pf = proxyFilter.value
  const list = realmAccounts.value.filter((a) => {
    if (pf === '__direct__' && a.proxySlot) return false
    if (pf && pf !== '__direct__' && a.proxySlot !== pf) return false
    if (q) {
      const hay = `${a.nickname || ''} ${a.note || ''} ${a.uid || ''} ${a.proxySlot || ''}`.toLowerCase()
      if (!hay.includes(q)) return false
    }
    return matchesStatusFilter(a, statusFilter.value)
  })

  const dir = sortAsc.value ? 1 : -1
  return [...list].sort((a, b) => {
    switch (sortKey.value) {
      case 'name':
        return dir * String(a.nickname || a.uid).localeCompare(String(b.nickname || b.uid))
      case 'inflight':
        return dir * (inflightOf(a.uid) - inflightOf(b.uid))
      case 'status':
        return dir * (primaryStatusRank(a) - primaryStatusRank(b))
      case 'schedulable':
        return dir * ((a.enabled ? 1 : 0) - (b.enabled ? 1 : 0))
      case 'lastUsed':
        return dir * ((liveOf(a.uid)?.last_at || 0) - (liveOf(b.uid)?.last_at || 0))
      case 'created':
        return dir * String(a.addedAt || '').localeCompare(String(b.addedAt || ''))
      default:
        // Ready & active first, then by recent usage
        if (Boolean(a.ready) !== Boolean(b.ready)) return a.ready ? -1 : 1
        if (Boolean(a.enabled) !== Boolean(b.enabled)) return a.enabled ? -1 : 1
        return (liveOf(b.uid)?.last_at || 0) - (liveOf(a.uid)?.last_at || 0)
    }
  })
})

function toggleSort(k: typeof sortKey.value) {
  if (sortKey.value === k) sortAsc.value = !sortAsc.value
  else {
    sortKey.value = k
    sortAsc.value = false
  }
}

function sortIconClass(k: typeof sortKey.value, isAsc: boolean) {
  return sortKey.value === k && sortAsc.value === isAsc
    ? 'text-primary-600 dark:text-primary-400'
    : 'text-gray-300 transition-colors dark:text-dark-500'
}

const totalPages = computed(() => Math.max(1, Math.ceil(filteredAccounts.value.length / pageSize.value)))
const pagedAccounts = computed(() => {
  const p = Math.min(page.value, totalPages.value)
  const start = (p - 1) * pageSize.value
  return filteredAccounts.value.slice(start, start + pageSize.value)
})
const pageStartIndex = computed(() => (filteredAccounts.value.length ? (page.value - 1) * pageSize.value + 1 : 0))
const pageEndIndex = computed(() => Math.min(filteredAccounts.value.length, page.value * pageSize.value))
const pageNumbers = computed(() => {
  const tot = totalPages.value
  const cur = page.value
  const out: number[] = []
  const s = Math.max(1, cur - 2)
  const e = Math.min(tot, s + 4)
  for (let i = s; i <= e; i++) out.push(i)
  return out
})

const allPageSelected = computed(
  () => pagedAccounts.value.length > 0 && pagedAccounts.value.every((a) => selectedUids.value.has(a.uid))
)
const somePageSelected = computed(() => pagedAccounts.value.some((a) => selectedUids.value.has(a.uid)))

function togglePageSelect() {
  const next = new Set(selectedUids.value)
  if (allPageSelected.value) {
    pagedAccounts.value.forEach((a) => next.delete(a.uid))
  } else {
    pagedAccounts.value.forEach((a) => next.add(a.uid))
  }
  selectedUids.value = next
}

function toggleSelectOne(uid: string) {
  const next = new Set(selectedUids.value)
  if (next.has(uid)) next.delete(uid)
  else next.add(uid)
  selectedUids.value = next
}

function selectAllFiltered() {
  selectedUids.value = new Set(filteredAccounts.value.map((a) => a.uid))
}

function clearSelection() {
  selectedUids.value = new Set()
}

async function loadAccounts(force = true) {
  loading.value = accounts.value.length === 0
  try {
    const [aList, pList] = await Promise.all([
      app.fetchAccounts(force),
      app.fetchProxySlots(false).catch(() => app.cachedProxySlots)
    ])
    accounts.value = aList || []
    proxySlots.value = (pList || []).filter((s: any) => s.enabled !== false)
  } catch (e: any) {
    app.toast('error', '加载账号失败', e?.message)
  } finally {
    loading.value = false
  }
}

async function loadLiveStats() {
  try {
    const r = await apiGet('/usage/account-live?realm=all', 8000)
    if (r?.accounts) liveMap.value = r.accounts
    if (r?.inflight) inflightMap.value = r.inflight
    if (r?.account_max_concurrent != null) accountMaxConcurrent.value = Number(r.account_max_concurrent)
    if (r?.sampled_time) liveSampledTime.value = r.sampled_time
  } catch {}
}

async function loadAccountsSilent() {
  if (document.hidden || editModal.open || refreshing.value || loading.value) return
  try {
    const aList = await app.fetchAccounts(true)
    if (Array.isArray(aList)) accounts.value = aList
  } catch {}
}

async function pollInflightFast() {
  if (document.hidden) return
  try {
    const r = await apiGet('/usage/inflight', 4000)
    if (r?.inflight) inflightMap.value = r.inflight
    if (r?.account_max_concurrent != null) accountMaxConcurrent.value = Number(r.account_max_concurrent)
    if (app.health && r?.total_inflight != null) {
      app.health = { ...app.health, inflight: Number(r.total_inflight) }
    }
  } catch {}
}

async function refreshAll(manual = false) {
  if (refreshing.value) return
  refreshing.value = true
  const t0 = Date.now()
  try {
    await Promise.all([loadAccounts(true), loadLiveStats(), app.refreshHealth()])
    if (manual) {
      const elapsed = Date.now() - t0
      if (elapsed < 420) await new Promise((r) => setTimeout(r, 420 - elapsed))
      const readyCnt = accounts.value.filter((a) => a.ready).length
      app.toast('success', '已刷新账号列表', `共 ${accounts.value.length} 个账号，${readyCnt} 个可用`)
    }
  } finally {
    refreshing.value = false
  }
}

async function toggleEnabled(a: any) {
  try {
    await apiPost('/accounts/set', { uid: a.uid, enabled: !a.enabled })
    a.enabled = !a.enabled
    app.toast('success', a.enabled ? '已启用调度' : '已暂停调度')
    loadAccounts()
  } catch (e: any) {
    app.toast('error', '切换失败', e?.message)
  }
}

const identityMenu = reactive({
  open: false,
  account: null as any,
  style: {} as Record<string, string>
})

function openIdentityMenu(a: any, ev: MouseEvent) {
  if (identityMenu.open && identityMenu.account?.uid === a.uid) {
    identityMenu.open = false
    return
  }
  const btn = ev.currentTarget as HTMLElement | null
  if (btn) {
    const r = btn.getBoundingClientRect()
    const menuW = 192
    const menuH = 148
    const left = Math.max(8, Math.min(r.right - menuW, window.innerWidth - menuW - 8))
    const openUp = window.innerHeight - r.bottom < menuH + 12 && r.top > menuH
    identityMenu.style = openUp
      ? { left: `${left}px`, bottom: `${window.innerHeight - r.top + 6}px` }
      : { left: `${left}px`, top: `${r.bottom + 6}px` }
  }
  identityMenu.account = a
  identityMenu.open = true
}

async function selectAccountProduct(a: any, next: string) {
  identityMenu.open = false
  if ((a.product || 'workbuddy') === next) return
  try {
    await apiPost('/accounts/product', { uid: a.uid, product: next })
    a.product = next
    app.toast('success', `出站身份已切换为 ${productLabel(next)}`)
  } catch (e: any) {
    app.toast('error', '切换身份失败', e?.message)
  }
}

async function refreshCreditsOne(uid: string) {
  rowBusy.value = uid
  try {
    await apiPost('/accounts/credits', { uid }, 35000)
    app.toast('success', '积分已更新')
    await loadAccounts()
  } catch (e: any) {
    app.toast('error', '查积分失败', e?.message)
  } finally {
    rowBusy.value = ''
  }
}

async function checkinOne(uid: string) {
  rowBusy.value = uid
  try {
    const r = await apiPost('/accounts/checkin', { uid }, 35000)
    const item = (r?.results || [])[0]
    if (item?.ok) app.toast('success', '签到成功', item.msg || 'OK')
    else app.toast('warning', '签到未成功', item?.error || item?.msg || '')
    await loadAccounts()
  } catch (e: any) {
    app.toast('error', '签到失败', e?.message)
  } finally {
    rowBusy.value = ''
  }
}

async function testOne(uid: string) {
  rowBusy.value = uid
  try {
    const r = await apiPost('/accounts/test', { uid }, 35000)
    if (r?.ok) app.toast('success', '测活通过', `${r.elapsed_ms || 0}ms · ${r.model || ''}`)
    else app.toast('warning', '测活未通过', r?.error || '未知原因')
    await loadAccounts()
  } catch (e: any) {
    app.toast('error', '测活失败', e?.message)
  } finally {
    rowBusy.value = ''
  }
}

async function refreshOne(uid: string) {
  rowBusy.value = uid
  try {
    const r = await apiPost('/accounts/refresh', { uid }, 35000)
    const item = (r?.results || [])[0]
    if (item?.ok) app.toast('success', '凭证续期成功')
    else app.toast('warning', '续期失败', item?.error || '凭证可能已撤销')
    await loadAccounts()
  } catch (e: any) {
    app.toast('error', '续期失败', e?.message)
  } finally {
    rowBusy.value = ''
  }
}

async function deleteOne(a: any) {
  if (!confirm(`确定删除账号 ${a.nickname || a.uid.slice(0, 10)}？此操作不可恢复。`)) return
  try {
    await apiPost('/accounts/delete', { uid: a.uid })
    selectedUids.value.delete(a.uid)
    app.toast('success', '已删除账号')
    await loadAccounts()
  } catch (e: any) {
    app.toast('error', '删除失败', e?.message)
  }
}

// ---- Single Edit Modal ----
const editModal = reactive({
  open: false,
  uid: '',
  nickname: '',
  note: '',
  proxySlot: '',
  product: 'workbuddy',
  maxConcurrency: 10,
  weight: 1,
  reserveCreditsOverride: '' as string | number,
  enabled: true,
  tasksEnabled: true,
  saving: false
})

function openEditModal(a: any) {
  editModal.open = true
  editModal.uid = a.uid
  editModal.nickname = a.nickname || a.uid.slice(0, 12)
  editModal.note = a.note || ''
  editModal.proxySlot = a.proxySlot || ''
  editModal.product = a.product || 'workbuddy'
  editModal.maxConcurrency = Number(a.maxConcurrency || 10)
  editModal.weight = Number(a.weight || 1)
  editModal.reserveCreditsOverride =
    a.reserveCreditsOverride != null ? Number(a.reserveCreditsOverride) : ''
  editModal.enabled = Boolean(a.enabled)
  editModal.tasksEnabled = a.tasksEnabled !== false
}

async function saveSingleEdit() {
  editModal.saving = true
  try {
    await apiPost('/accounts/set', {
      uid: editModal.uid,
      note: editModal.note,
      proxySlot: editModal.proxySlot,
      maxConcurrency: Math.max(1, Math.min(200, Number(editModal.maxConcurrency || 10))),
      weight: Number(editModal.weight || 1),
      reserveCreditsOverride:
        String(editModal.reserveCreditsOverride ?? '').trim() === ''
          ? null
          : Math.max(0, Number(editModal.reserveCreditsOverride)),
      enabled: editModal.enabled,
      tasksEnabled: editModal.tasksEnabled
    })
    await apiPost('/accounts/product', { uid: editModal.uid, product: editModal.product })
    editModal.open = false
    app.toast('success', '账号配置已保存')
    await Promise.all([loadAccounts(true), app.refreshHealth()])
  } catch (e: any) {
    app.toast('error', '保存失败', e?.message)
  } finally {
    editModal.saving = false
  }
}

// ---- Bulk Edit Modal ----
const bulkModal = reactive({
  open: false,
  uids: [] as string[],
  applyEnabled: false,
  enabled: true,
  applyProxy: false,
  proxySlot: '',
  applyProduct: false,
  product: 'workbuddy',
  applyMaxConc: false,
  maxConcurrency: 10,
  applyNote: false,
  note: '',
  saving: false,
  done: 0
})

function openBulkEditModal(allFiltered: boolean) {
  const list = allFiltered
    ? filteredAccounts.value.map((a) => a.uid)
    : Array.from(selectedUids.value)
  if (!list.length) {
    app.toast('warning', '没有可编辑的账号')
    return
  }
  bulkModal.uids = list
  bulkModal.applyEnabled = false
  bulkModal.applyProxy = false
  bulkModal.applyProduct = false
  bulkModal.applyMaxConc = false
  bulkModal.maxConcurrency = 10
  bulkModal.applyNote = false
  bulkModal.done = 0
  bulkModal.open = true
}

async function commitBulkEdit() {
  if (!bulkModal.applyEnabled && !bulkModal.applyProxy && !bulkModal.applyProduct && !bulkModal.applyMaxConc && !bulkModal.applyNote) {
    app.toast('warning', '请至少勾选一项要修改的字段')
    return
  }
  bulkModal.saving = true
  bulkModal.done = 0
  try {
    const queue = [...bulkModal.uids]
    const workers = Array.from({ length: 6 }, async () => {
      while (queue.length) {
        const uid = queue.shift()!
        const patch: Record<string, any> = { uid }
        if (bulkModal.applyEnabled) patch.enabled = bulkModal.enabled
        if (bulkModal.applyProxy) patch.proxySlot = bulkModal.proxySlot
        if (bulkModal.applyMaxConc) patch.maxConcurrency = Math.max(1, Math.min(200, Number(bulkModal.maxConcurrency || 10)))
        if (bulkModal.applyNote) patch.note = bulkModal.note
        if (Object.keys(patch).length > 1) {
          await apiPost('/accounts/set', patch).catch(() => {})
        }
        if (bulkModal.applyProduct) {
          await apiPost('/accounts/product', { uid, product: bulkModal.product }).catch(() => {})
        }
        bulkModal.done++
      }
    })
    await Promise.all(workers)
    bulkModal.open = false
    clearSelection()
    app.toast('success', `已完成 ${bulkModal.done} 个账号批量修改`)
    await Promise.all([loadAccounts(true), app.refreshHealth()])
  } finally {
    bulkModal.saving = false
  }
}

// ---- Batch Tools ----
async function runBatchDelete(allFiltered: boolean) {
  const uids = allFiltered
    ? filteredAccounts.value.map((a) => a.uid)
    : Array.from(selectedUids.value)
  if (!uids.length) {
    app.toast('warning', '请先勾选要删除的账号')
    return
  }
  const label = allFiltered ? `当前筛选出的全部 ${uids.length} 个账号` : `已勾选的 ${uids.length} 个账号`
  if (!confirm(`确定永久删除${label}？\n\n此操作将直接删除对应的账号文件，不可恢复！`)) return
  if (uids.length >= 20 && !confirm(`再次确认：即将一次性删除 ${uids.length} 个 WB 账号，确定继续？`)) return

  busyAction.value = 'batch-delete'
  try {
    const r = await apiPost('/accounts/batch-delete', { uids }, 60000)
    clearSelection()
    app.toast('success', '一键批量删除完成', `已永久删除 ${r?.deleted || 0} 个账号`)
    await refreshAll()
  } catch (e: any) {
    app.toast('error', '批量删除失败', e?.message)
  } finally {
    busyAction.value = ''
  }
}

function startPollingJob(job: any, onDoneToast: (j: any) => void) {
  if (jobPollTimer) {
    clearInterval(jobPollTimer)
    jobPollTimer = null
  }
  activeJob.value = job
  let tick = 0
  jobPollTimer = window.setInterval(async () => {
    tick++
    try {
      const r = await apiGet(`/accounts/batch-job?id=${encodeURIComponent(job.id)}`, 8000)
      if (!r?.job) {
        if (jobPollTimer) clearInterval(jobPollTimer)
        jobPollTimer = null
        busyAction.value = ''
        return
      }
      activeJob.value = r.job
      // Refresh visible account rows every ~2.5s while running so user sees credits/checkin updating live
      if (tick % 3 === 0 || r.job.finished) {
        loadAccounts()
      }
      if (r.job.finished) {
        if (jobPollTimer) clearInterval(jobPollTimer)
        jobPollTimer = null
        busyAction.value = ''
        onDoneToast(r.job)
      }
    } catch {}
  }, 750)
}

async function runBatchCheckin() {
  busyAction.value = 'checkin'
  try {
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
    const s = r?.summary
    app.toast(
      'success',
      'Buddy 加油站签到完成',
      s
        ? `新签 ${s.checked || 0} 个 · 已签跳过 ${s.skipped_today || 0} 个 · 失败 ${s.failed || 0} 个`
        : '执行完成'
    )
    busyAction.value = ''
    await loadAccounts()
  } catch (e: any) {
    busyAction.value = ''
    app.toast('error', '批量签到失败', e?.message)
  }
}

async function runAssignSlots() {
  busyAction.value = 'assign'
  try {
    const realm = realmFilter.value
    const r = await apiPost('/accounts/assign-slots', { realm, rebalance: false })
    if (r?.assigned > 0) {
      app.toast('success', '代理分配完成', `已循环分配给 ${r.assigned} 个未绑定账号`)
      await loadAccounts()
      return
    }
    if (r?.total_enabled > 0) {
      if (confirm(`当前 ${r.total_enabled} 个已启用账号均已绑定代理，是否按 ${r.slots} 个代理槽从头重新循环均匀分配？`)) {
        const r2 = await apiPost('/accounts/assign-slots', { realm, rebalance: true })
        app.toast('success', '代理重分配完成', `已从头循环重新分配 ${r2.assigned} 个账号`)
        await loadAccounts()
      }
    }
  } catch (e: any) {
    app.toast('error', '分配代理失败', e?.message)
  } finally {
    busyAction.value = ''
  }
}

async function runBatchCredits() {
  busyAction.value = 'credits'
  try {
    const r = await apiPost('/accounts/credits', { realm: realmFilter.value, async: true }, 15000)
    if (r?.async && r?.job) {
      startPollingJob(r.job, (j) => {
        app.toast(
          'success',
          `积分刷新完成 (${((j.elapsed_ms || 0) / 1000).toFixed(1)}s)`,
          `成功 ${j.ok || 0} / ${j.total || 0} · 失败 ${j.failed || 0}`
        )
      })
      return
    }
    app.toast('success', '积分刷新完成', `已刷新 ${r?.count || 0} 个账号`)
    busyAction.value = ''
    await loadAccounts()
  } catch (e: any) {
    busyAction.value = ''
    app.toast('error', '刷新积分失败', e?.message)
  }
}

async function runBatchRefresh() {
  busyAction.value = 'refresh'
  try {
    const r = await apiPost('/accounts/refresh', { realm: realmFilter.value, async: true }, 15000)
    if (r?.async && r?.job) {
      startPollingJob(r.job, (j) => {
        app.toast(
          'success',
          `凭证续期完成 (${((j.elapsed_ms || 0) / 1000).toFixed(1)}s)`,
          `成功 ${j.ok || 0} / ${j.total || 0} · 失败 ${j.failed || 0}`
        )
      })
      return
    }
    const okN = (r?.results || []).filter((x: any) => x.ok).length
    app.toast('success', '凭证批量续期完成', `成功 ${okN} / ${(r?.results || []).length}`)
    busyAction.value = ''
    await loadAccounts()
  } catch (e: any) {
    busyAction.value = ''
    app.toast('error', '批量续期失败', e?.message)
  }
}

async function runBatchTest() {
  busyAction.value = 'test'
  try {
    const r = await apiPost('/accounts/test', { realm: realmFilter.value, async: true }, 15000)
    if (r?.async && r?.job) {
      startPollingJob(r.job, (j) => {
        app.toast(
          'success',
          `批量测活完成 (${((j.elapsed_ms || 0) / 1000).toFixed(1)}s)`,
          `通过 ${j.ok || 0} / ${j.total || 0} · 失败 ${j.failed || 0}`
        )
      })
      return
    }
    const s = r?.summary || {}
    app.toast('success', '批量测活完成', `通过 ${s.passed || 0} / ${s.tested || 0}，失败 ${s.failed || 0}`)
    busyAction.value = ''
    await loadAccounts()
  } catch (e: any) {
    busyAction.value = ''
    app.toast('error', '批量测活失败', e?.message)
  }
}

async function runExport() {
  try {
    const data = await apiGet(`/accounts/export?realm=${realmFilter.value}`, 20000)
    const blob = new Blob([JSON.stringify(data, null, 2)], { type: 'application/json' })
    const url = URL.createObjectURL(blob)
    const a = document.createElement('a')
    a.href = url
    a.download = `wb-accounts-${todayPrefix()}.json`
    a.click()
    URL.revokeObjectURL(url)
    app.toast('success', '已导出账号 JSON')
  } catch (e: any) {
    app.toast('error', '导出失败', e?.message)
  }
}

async function runCleanupDead() {
  try {
    const dry = await apiPost('/accounts/cleanup-dead', {
      scope: 'revoked',
      action: 'disable',
      realm: realmFilter.value,
      dryRun: true
    })
    const cnt = Number(dry?.count || 0)
    if (!cnt) {
      app.toast('info', '没有凭证失效（12153）的死号')
      return
    }
    const del = confirm(`检测到 ${cnt} 个失效死号。\n\n点「确定」永久删除这些死号文件；\n点「取消」仅批量停用（保留文件）。`)
    const action = del ? 'delete' : 'disable'
    if (del && !confirm(`再次确认：永久删除这 ${cnt} 个失效账号文件？`)) return
    const res = await apiPost('/accounts/cleanup-dead', {
      scope: 'revoked',
      action,
      realm: realmFilter.value,
      dryRun: false
    })
    app.toast('success', `${action === 'delete' ? '已删除' : '已停用'} ${res.count || 0} 个失效号`)
    await loadAccounts()
  } catch (e: any) {
    app.toast('error', '清理失败', e?.message)
  }
}

// ---- File Import Modal ----
const importModal = reactive({
  open: false,
  files: [] as File[],
  label: '',
  loading: false,
  committing: false,
  error: '',
  preview: null as any,
  autoProxy: true,
  overwrite: false
})
const importCommitCount = computed(() => {
  const r = importModal.preview?.result
  if (!r) return 0
  return (r.added?.length || 0) + (r.updated?.length || 0)
})
const canCommitImport = computed(() => importModal.files.length > 0 && importCommitCount.value > 0)

function openImportModal() {
  importModal.open = true
  importModal.files = []
  importModal.label = ''
  importModal.error = ''
  importModal.preview = null
  importModal.overwrite = false
  importModal.autoProxy = true
}
function onPickFiles(e: Event) {
  const input = e.target as HTMLInputElement
  const list = input.files ? Array.from(input.files) : []
  if (list.length) previewFiles(list)
  input.value = ''
}
function onDropFiles(e: DragEvent) {
  const list = e.dataTransfer?.files ? Array.from(e.dataTransfer.files) : []
  if (list.length) previewFiles(list)
}
async function previewFiles(files: File[]) {
  importModal.files = files
  importModal.label = files.length === 1 ? files[0].name : `${files[0].name} 等 ${files.length} 个文件`
  importModal.loading = true
  importModal.error = ''
  importModal.preview = null
  try {
    const fd = new FormData()
    files.forEach((f) => fd.append('files', f, f.name))
    fd.append('dryRun', '1')
    fd.append('overwrite', importModal.overwrite ? '1' : '0')
    fd.append('autoAssignProxy', importModal.autoProxy ? '1' : '0')
    importModal.preview = await apiUpload('/accounts/import/file', fd)
  } catch (e: any) {
    importModal.error = e?.message || '解析失败'
  } finally {
    importModal.loading = false
  }
}
function rerunImportPreview() {
  if (importModal.files.length) previewFiles(importModal.files)
}
async function commitFileImport() {
  if (!importModal.files.length) return
  importModal.committing = true
  try {
    const fd = new FormData()
    importModal.files.forEach((f) => fd.append('files', f, f.name))
    fd.append('dryRun', '0')
    fd.append('overwrite', importModal.overwrite ? '1' : '0')
    fd.append('autoAssignProxy', importModal.autoProxy ? '1' : '0')
    const r = await apiUpload('/accounts/import/file', fd)
    const res = r?.result || {}
    app.toast(
      'success',
      '热导入完成',
      `新增 ${res.added?.length || 0} · 覆盖 ${res.updated?.length || 0} · 跳过 ${res.skipped?.length || 0}`
    )
    importModal.open = false
    await loadAccounts()
  } catch (e: any) {
    app.toast('error', '导入失败', e?.message)
  } finally {
    importModal.committing = false
  }
}

// ---- OAuth Login Modal ----
const oauthModal = reactive({
  open: false,
  realm: 'cn' as 'cn' | 'intl',
  proxySlot: 'auto',
  starting: false,
  state: '',
  authUrl: '',
  statusText: ''
})
let oauthPollTimer: number | null = null

function openOAuthModal() {
  oauthModal.open = true
  oauthModal.state = ''
  oauthModal.authUrl = ''
  oauthModal.statusText = ''
}
function closeOAuthModal() {
  if (oauthPollTimer) {
    clearInterval(oauthPollTimer)
    oauthPollTimer = null
  }
  if (oauthModal.state) {
    apiPost('/accounts/login/cancel', { state: oauthModal.state }).catch(() => {})
  }
  oauthModal.open = false
  oauthModal.state = ''
}
async function startOAuthLogin() {
  oauthModal.starting = true
  oauthModal.statusText = ''
  try {
    const r = await apiPost('/accounts/login/start', {
      realm: oauthModal.realm,
      platform: 'CLI',
      proxySlot: oauthModal.proxySlot
    })
    oauthModal.state = r.state
    oauthModal.authUrl = r.authUrl
    oauthModal.statusText = '等待扫码授权中...'
    oauthPollTimer = window.setInterval(async () => {
      if (!oauthModal.state) return
      try {
        const p = await apiPost('/accounts/login/poll', { state: oauthModal.state })
        if (p?.status === 'ok') {
          if (oauthPollTimer) clearInterval(oauthPollTimer)
          oauthPollTimer = null
          oauthModal.state = ''
          oauthModal.open = false
          app.toast('success', 'OAuth 登录成功', p.account?.nickname || p.account?.uid)
          await loadAccounts()
        } else if (p?.status === 'error') {
          oauthModal.statusText = '登录失败：' + (p.message || '已超时')
        }
      } catch {}
    }, 2500)
  } catch (e: any) {
    oauthModal.statusText = '发起登录失败：' + (e?.message || '')
  } finally {
    oauthModal.starting = false
  }
}

// ---- API Key Modal ----
const apiKeyModal = reactive({
  open: false,
  key: '',
  nickname: '',
  saving: false,
  error: ''
})
function openApiKeyModal() {
  apiKeyModal.open = true
  apiKeyModal.key = ''
  apiKeyModal.nickname = ''
  apiKeyModal.error = ''
}
async function commitApiKey() {
  if (!apiKeyModal.key.trim()) {
    apiKeyModal.error = '请填入 API Key'
    return
  }
  apiKeyModal.saving = true
  apiKeyModal.error = ''
  try {
    await apiPost('/accounts/add-api-key', {
      key: apiKeyModal.key.trim(),
      nickname: apiKeyModal.nickname.trim(),
      realm: 'cn'
    })
    apiKeyModal.open = false
    app.toast('success', 'API Key 账号已添加')
    await loadAccounts()
  } catch (e: any) {
    apiKeyModal.error = e?.message || '验证失败'
  } finally {
    apiKeyModal.saving = false
  }
}

function onDocClick(e: MouseEvent) {
  const target = e.target as HTMLElement | null
  if (moreMenuOpen.value && moreMenuRef.value && target && !moreMenuRef.value.contains(target)) {
    moreMenuOpen.value = false
  }
  if (identityMenu.open && target && !target.closest('.wb-identity-popover')) {
    identityMenu.open = false
  }
}

onMounted(() => {
  // Show cached accounts immediately if warm, then revalidate smoothly
  loadAccounts(accounts.value.length === 0)
  loadLiveStats()
  pollInflightFast()
  // Ultra-lightweight 2s polling for live per-account inflight capacity badges;
  // 15s polling for full 60m TPS/TTFT/cache/5h/24h analytics metrics.
  inflightTimer = window.setInterval(pollInflightFast, 2000)
  liveTimer = window.setInterval(() => {
    if (document.hidden) return
    loadLiveStats()
    loadAccountsSilent()
    app.refreshHealth()
  }, 15000)
  document.addEventListener('click', onDocClick)
})

onBeforeUnmount(() => {
  document.removeEventListener('click', onDocClick)
  if (inflightTimer) clearInterval(inflightTimer)
  if (liveTimer) clearInterval(liveTimer)
  if (jobPollTimer) clearInterval(jobPollTimer)
  if (oauthPollTimer) clearInterval(oauthPollTimer)
})
</script>
