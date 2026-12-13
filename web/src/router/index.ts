import { createRouter, createWebHistory } from 'vue-router'
import { useAppStore } from '@/stores/app'
import LoginView from '@/views/LoginView.vue'
import DashboardView from '@/views/DashboardView.vue'
import AccountsView from '@/views/AccountsView.vue'
import TasksView from '@/views/TasksView.vue'
import ProxiesView from '@/views/ProxiesView.vue'
import UsageView from '@/views/UsageView.vue'
import LogsView from '@/views/LogsView.vue'
import SettingsView from '@/views/SettingsView.vue'

// Static eager imports: with gzip compression the entire 6-page console bundle is
// only ~140 KB total (downloaded once on entry), so clicking ANY sidebar tab for
// the first time has ZERO network JS-chunk download delay!
const router = createRouter({
  history: createWebHistory(),
  routes: [
    { path: '/', redirect: '/dashboard' },
    {
      path: '/login',
      name: 'login',
      component: LoginView,
      meta: { public: true, title: '登录' }
    },
    {
      path: '/dashboard',
      name: 'dashboard',
      component: DashboardView,
      meta: { title: '仪表盘', desc: 'WB 账号健康度、实时并发与今日调用趋势' }
    },
    {
      path: '/accounts',
      name: 'accounts',
      component: AccountsView,
      meta: { title: 'WB 账号管理', desc: '导入 (.json/.zip/.rar)、OAuth 扫码、加油站签到、循环分配代理与死号清理' }
    },
    {
      path: '/tasks',
      name: 'tasks',
      component: TasksView,
      meta: { title: '猫猫与奖励', desc: '猫猫旅行、猫猫能量、连登阶梯兑换抽奖、成长任务与加油站签到记录' }
    },
    {
      path: '/proxies',
      name: 'proxies',
      component: ProxiesView,
      meta: { title: '代理节点', desc: 'HTTP / HTTPS / SOCKS5 代理槽位与出口测活' }
    },
    {
      path: '/usage',
      name: 'usage',
      component: UsageView,
      meta: { title: '用量与归档', desc: 'Token 统计、调用明细与 usage.jsonl 按月压缩归档' }
    },
    {
      path: '/logs',
      name: 'logs',
      component: LogsView,
      meta: { title: '实时日志', desc: '纯 Go 网关运行日志与 SSE 实时推送' }
    },
    {
      path: '/settings',
      name: 'settings',
      component: SettingsView,
      meta: { title: '系统设置', desc: 'API Keys、单号并发、密码与后台调度器' }
    },
    { path: '/:pathMatch(.*)*', redirect: '/dashboard' }
  ]
})

router.beforeEach(async (to) => {
  const app = useAppStore()
  if (!app.authChecked) {
    await app.checkAuth()
  }
  if (!to.meta.public && !app.authed) {
    return '/login'
  }
  if (to.path === '/login' && app.authed) {
    return '/dashboard'
  }
  if (app.authed && !app.health) {
    app.refreshHealth()
  }
})

export default router
