<template>
  <div class="relative flex min-h-screen items-center justify-center overflow-hidden p-4">
    <!-- Sub2API AuthLayout background -->
    <div
      class="absolute inset-0 bg-gradient-to-br from-gray-50 via-primary-50/30 to-gray-100 dark:from-dark-950 dark:via-dark-900 dark:to-dark-950"
    />
    <div class="pointer-events-none absolute inset-0 overflow-hidden">
      <div class="absolute -right-40 -top-40 h-80 w-80 rounded-full bg-primary-400/20 blur-3xl" />
      <div class="absolute -bottom-40 -left-40 h-80 w-80 rounded-full bg-primary-500/15 blur-3xl" />
      <div
        class="absolute inset-0 bg-[linear-gradient(rgba(20,184,166,0.03)_1px,transparent_1px),linear-gradient(90deg,rgba(20,184,166,0.03)_1px,transparent_1px)] bg-[size:64px_64px]"
      />
    </div>

    <div class="relative z-10 w-full max-w-md">
      <div class="mb-8 text-center">
        <div
          class="mb-4 inline-flex h-16 w-16 items-center justify-center overflow-hidden rounded-2xl shadow-lg shadow-primary-500/30"
        >
          <img src="/logo.svg?v=w2" alt="WB2API" class="h-full w-full object-contain" />
        </div>
        <h1
          class="mb-1.5 bg-gradient-to-r from-primary-600 to-primary-500 bg-clip-text text-3xl font-bold text-transparent"
        >
          WB2API
        </h1>
        <p class="text-sm text-gray-500 dark:text-dark-400">
          WorkBuddy 纯 Go 多账号网关控制台
        </p>
      </div>

      <div class="card-glass rounded-2xl p-8 shadow-glass">
        <h2 class="mb-1 text-center text-xl font-bold text-gray-900 dark:text-white">欢迎回来</h2>
        <p class="mb-6 text-center text-sm text-gray-500 dark:text-dark-400">
          请输入控制台访问密码以管理 WB 账号池
        </p>

        <form @submit.prevent="handleLogin" class="space-y-4">
          <div>
            <label class="input-label">访问密码</label>
            <div class="relative">
              <Lock class="pointer-events-none absolute left-3.5 top-1/2 h-4 w-4 -translate-y-1/2 text-gray-400" />
              <input
                v-model="password"
                :type="showPwd ? 'text' : 'password'"
                class="input pl-10 pr-10"
                placeholder="请输入面板密码"
                autocomplete="current-password"
                autofocus
              />
              <button
                type="button"
                class="absolute right-3 top-1/2 -translate-y-1/2 text-gray-400 hover:text-gray-600 dark:hover:text-gray-200"
                @click="showPwd = !showPwd"
              >
                <EyeOff v-if="showPwd" class="h-4 w-4" />
                <Eye v-else class="h-4 w-4" />
              </button>
            </div>
          </div>

          <label class="flex cursor-pointer items-center gap-2 text-sm text-gray-600 dark:text-gray-300">
            <input
              v-model="remember"
              type="checkbox"
              class="h-4 w-4 rounded border-gray-300 text-primary-600 focus:ring-primary-500"
            />
            保持登录状态
          </label>

          <p v-if="errMsg" class="rounded-xl bg-red-50 px-3 py-2 text-xs text-red-600 dark:bg-red-900/25 dark:text-red-300">
            {{ errMsg }}
          </p>

          <button type="submit" class="btn btn-primary w-full" :disabled="submitting">
            <LogIn class="h-4 w-4" />
            <span>{{ submitting ? '验证中...' : '登录控制台' }}</span>
          </button>

          <p
            v-if="app.defaultPassword"
            class="text-center text-xs text-amber-600 dark:text-amber-400"
          >
            当前为默认密码 <b>admin</b>，登录后建议在「系统设置」修改
          </p>
        </form>
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import { ref } from 'vue'
import { useRouter } from 'vue-router'
import { Lock, Eye, EyeOff, LogIn } from 'lucide-vue-next'
import { useAppStore } from '@/stores/app'

const router = useRouter()
const app = useAppStore()

const password = ref('')
const remember = ref(true)
const showPwd = ref(false)
const submitting = ref(false)
const errMsg = ref('')

async function handleLogin() {
  if (!password.value.trim()) {
    errMsg.value = '请输入访问密码'
    return
  }
  submitting.value = true
  errMsg.value = ''
  try {
    await app.login(password.value, remember.value)
    app.toast('success', '登录成功')
    router.replace('/dashboard')
  } catch (e: any) {
    errMsg.value = e?.message || '密码错误或登录失败'
  } finally {
    submitting.value = false
  }
}
</script>
