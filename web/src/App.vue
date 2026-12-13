<template>
  <router-view />
  <ToastStack />
</template>

<script setup lang="ts">
import { onMounted } from 'vue'
import ToastStack from '@/components/common/ToastStack.vue'
import { useAppStore } from '@/stores/app'

const app = useAppStore()
onMounted(() => {
  app.applyTheme(app.theme)
})
</script>
