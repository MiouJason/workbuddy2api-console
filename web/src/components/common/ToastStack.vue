<template>
  <div class="pointer-events-none fixed right-4 top-4 z-[100] flex flex-col gap-2.5">
    <div
      v-for="item in app.toasts"
      :key="item.id"
      class="toast pointer-events-auto relative static flex items-start gap-3"
      :class="{
        'toast-success': item.kind === 'success',
        'toast-error': item.kind === 'error',
        'toast-warning': item.kind === 'warning',
        'toast-info': item.kind === 'info'
      }"
    >
      <div class="min-w-0 flex-1">
        <p class="text-sm font-semibold text-gray-900 dark:text-white">{{ item.title }}</p>
        <p v-if="item.message" class="mt-0.5 break-words text-xs text-gray-500 dark:text-dark-400">
          {{ item.message }}
        </p>
      </div>
      <button
        type="button"
        @click="app.dismissToast(item.id)"
        class="rounded-lg p-1 text-gray-400 hover:bg-gray-100 hover:text-gray-600 dark:hover:bg-dark-700"
      >
        <X class="h-4 w-4" />
      </button>
    </div>
  </div>
</template>

<script setup lang="ts">
import { X } from 'lucide-vue-next'
import { useAppStore } from '@/stores/app'

const app = useAppStore()
</script>
