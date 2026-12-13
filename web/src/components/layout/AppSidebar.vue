<template>
  <!-- Mobile backdrop -->
  <div
    v-if="app.mobileSidebarOpen"
    class="fixed inset-0 z-30 bg-black/50 backdrop-blur-sm lg:hidden"
    @click="app.mobileSidebarOpen = false"
  />

  <aside
    class="sidebar"
    :class="[
      app.sidebarCollapsed ? 'w-[72px]' : 'w-64',
      { '-translate-x-full lg:translate-x-0': !app.mobileSidebarOpen }
    ]"
  >
    <!-- Brand -->
    <div
      class="sidebar-header"
      :class="app.sidebarCollapsed ? 'justify-center px-3' : 'justify-between px-5'"
    >
      <router-link
        to="/dashboard"
        class="flex min-w-0 items-center gap-3"
        @click="app.mobileSidebarOpen = false"
      >
        <div
          class="flex h-9 w-9 shrink-0 items-center justify-center overflow-hidden rounded-xl shadow-glow"
        >
          <img src="/logo.svg?v=w2" alt="WB2API" class="h-full w-full object-contain" />
        </div>
        <div v-if="!app.sidebarCollapsed" class="min-w-0">
          <div class="flex items-center gap-1.5">
            <span class="truncate text-base font-bold text-gray-900 dark:text-white">WB2API</span>
            <span
              class="rounded-md bg-primary-100 px-1.5 py-0.5 font-mono text-[10px] font-semibold text-primary-700 dark:bg-primary-900/30 dark:text-primary-300"
            >
              GO
            </span>
          </div>
          <p class="truncate text-[11px] text-gray-400 dark:text-dark-400">WorkBuddy Console</p>
        </div>
      </router-link>
    </div>

    <!-- Navigation -->
    <nav class="sidebar-nav">
      <div class="sidebar-section">
        <div v-if="!app.sidebarCollapsed" class="sidebar-section-title">WorkBuddy 管理</div>
        <router-link
          v-for="item in navItems"
          :key="item.to"
          :to="item.to"
          class="sidebar-link mb-1"
          :class="{
            'sidebar-link-active': route.path === item.to,
            'justify-center px-0': app.sidebarCollapsed
          }"
          :title="app.sidebarCollapsed ? item.label : undefined"
          @click="app.mobileSidebarOpen = false"
        >
          <component :is="item.icon" class="h-5 w-5 shrink-0" />
          <span v-if="!app.sidebarCollapsed" class="truncate">{{ item.label }}</span>
        </router-link>
      </div>
    </nav>

    <!-- Bottom Go Engine status + collapse button -->
    <div class="border-t border-gray-100 p-3 dark:border-dark-800">
      <div
        v-if="!app.sidebarCollapsed"
        class="mb-2 rounded-xl border border-gray-100 bg-gray-50/80 p-3 dark:border-dark-700/60 dark:bg-dark-800/60"
      >
        <div class="flex items-center justify-between text-xs">
          <span class="flex items-center gap-1.5 font-medium text-gray-700 dark:text-gray-200">
            <span
              class="h-2 w-2 rounded-full"
              :class="app.health?.ok ? 'bg-emerald-500' : 'bg-amber-400'"
            />
            纯 Go 引擎
          </span>
          <span class="font-mono text-[11px] text-primary-600 dark:text-primary-400">
            {{ app.health?.tls_profile ? `uTLS:${app.health.tls_profile}` : 'Go' }}
          </span>
        </div>
        <div class="mt-2 grid grid-cols-2 gap-2 text-center">
          <div class="rounded-lg bg-white px-2 py-1.5 dark:bg-dark-900/70">
            <div class="font-mono text-xs font-bold text-gray-900 dark:text-white">
              {{ app.health?.accounts_ready ?? '-' }}/{{ app.health?.accounts ?? '-' }}
            </div>
            <div class="text-[10px] text-gray-400">就绪号</div>
          </div>
          <div class="rounded-lg bg-white px-2 py-1.5 dark:bg-dark-900/70">
            <div class="font-mono text-xs font-bold text-primary-600 dark:text-primary-400">
              {{ app.health?.inflight ?? 0 }}/{{ app.health?.total_capacity_current_realm ?? app.health?.total_capacity ?? 0 }}
            </div>
            <div class="text-[10px] text-gray-400">实时/总容量</div>
          </div>
        </div>
      </div>

      <button
        type="button"
        @click="app.toggleSidebar()"
        class="hidden w-full items-center justify-center gap-2 rounded-xl px-3 py-2 text-xs font-medium text-gray-500 transition-colors hover:bg-gray-100 hover:text-gray-900 dark:text-dark-400 dark:hover:bg-dark-800 dark:hover:text-white lg:flex"
      >
        <PanelLeftClose v-if="!app.sidebarCollapsed" class="h-4 w-4" />
        <PanelLeftOpen v-else class="h-4 w-4" />
        <span v-if="!app.sidebarCollapsed">收起侧栏</span>
      </button>
    </div>
  </aside>
</template>

<script setup lang="ts">
import { useRoute } from 'vue-router'
import {
  LayoutDashboard,
  Users,
  Cat,
  Network,
  BarChart3,
  Terminal,
  Settings,
  PanelLeftClose,
  PanelLeftOpen
} from 'lucide-vue-next'
import { useAppStore } from '@/stores/app'

const route = useRoute()
const app = useAppStore()

const navItems = [
  { to: '/dashboard', label: '仪表盘', icon: LayoutDashboard },
  { to: '/accounts', label: 'WB 账号管理', icon: Users },
  { to: '/tasks', label: '猫猫与奖励', icon: Cat },
  { to: '/proxies', label: '代理节点', icon: Network },
  { to: '/usage', label: '用量与归档', icon: BarChart3 },
  { to: '/logs', label: '实时日志', icon: Terminal },
  { to: '/settings', label: '系统设置', icon: Settings }
]
</script>
