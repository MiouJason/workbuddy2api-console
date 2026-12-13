<template>
  <header class="glass sticky top-0 z-20 border-b border-gray-200/60 dark:border-dark-700/60">
    <div class="flex h-16 items-center justify-between gap-3 px-4 md:px-6">
      <!-- Left: Mobile hamburger + route title -->
      <div class="flex min-w-0 items-center gap-3">
        <button
          type="button"
          class="btn-ghost rounded-xl p-2 lg:hidden"
          aria-label="打开菜单"
          @click="app.mobileSidebarOpen = !app.mobileSidebarOpen"
        >
          <Menu class="h-5 w-5" />
        </button>

        <div class="min-w-0">
          <h1 class="truncate text-base font-semibold text-gray-900 dark:text-white sm:text-lg">
            {{ pageTitle }}
          </h1>
          <p v-if="pageDesc" class="hidden truncate text-xs text-gray-500 dark:text-dark-400 sm:block">
            {{ pageDesc }}
          </p>
        </div>
      </div>

      <!-- Right: Live concurrency + realm pill + theme + logout -->
      <div class="flex shrink-0 items-center gap-2 sm:gap-2.5">
        <div
          class="hidden items-center gap-1.5 rounded-xl bg-primary-50 px-3 py-1.5 text-xs font-semibold text-primary-700 dark:bg-primary-900/25 dark:text-primary-300 sm:flex"
          title="实时并发请求数 / 账号池总容量（可调度账号数 × 单号容量）"
        >
          <Zap class="h-3.5 w-3.5" />
          <span class="font-mono">{{ app.health?.inflight ?? 0 }}</span>
          <span class="text-primary-500/70">
            / {{ app.health?.total_capacity_current_realm ?? app.health?.total_capacity ?? 0 }}
          </span>
        </div>

        <span
          class="inline-flex items-center gap-1.5 rounded-xl border border-gray-200 bg-white px-2.5 py-1.5 text-xs font-medium text-gray-700 dark:border-dark-700 dark:bg-dark-800 dark:text-gray-200"
        >
          <span class="h-2 w-2 rounded-full bg-emerald-500" />
          {{ app.activeRealm === 'cn' ? '国内版 CN' : '国际版 Intl' }}
        </span>

        <button
          type="button"
          class="rounded-xl border border-gray-200 bg-white p-2 text-gray-600 transition-colors hover:bg-gray-50 dark:border-dark-700 dark:bg-dark-800 dark:text-gray-300 dark:hover:bg-dark-700"
          :title="`主题：${themeLabel}（点击切换）`"
          @click="app.cycleTheme()"
        >
          <Sun v-if="app.theme === 'light'" class="h-4 w-4" />
          <Moon v-else-if="app.theme === 'dark'" class="h-4 w-4" />
          <Monitor v-else class="h-4 w-4" />
        </button>

        <button
          type="button"
          class="rounded-xl border border-gray-200 bg-white p-2 text-gray-600 transition-colors hover:border-red-200 hover:bg-red-50 hover:text-red-600 dark:border-dark-700 dark:bg-dark-800 dark:text-gray-300 dark:hover:border-red-900/60 dark:hover:bg-red-900/20 dark:hover:text-red-400"
          title="退出登录"
          @click="handleLogout"
        >
          <LogOut class="h-4 w-4" />
        </button>
      </div>
    </div>
  </header>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { Menu, Zap, Sun, Moon, Monitor, LogOut } from 'lucide-vue-next'
import { useAppStore } from '@/stores/app'

const route = useRoute()
const router = useRouter()
const app = useAppStore()

const pageTitle = computed(() => String(route.meta?.title || 'WB2API'))
const pageDesc = computed(() => String(route.meta?.desc || ''))
const themeLabel = computed(() =>
  app.theme === 'light' ? '浅色' : app.theme === 'dark' ? '深色' : '跟随系统'
)

async function handleLogout() {
  await app.logout()
  router.replace('/login')
}
</script>
