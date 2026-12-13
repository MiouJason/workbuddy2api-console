<template>
  <div ref="containerRef" class="relative inline-block w-full">
    <button
      ref="triggerRef"
      type="button"
      :disabled="disabled"
      :aria-expanded="isOpen"
      aria-haspopup="listbox"
      class="wb-select-trigger"
      :class="[
        size === 'sm' ? 'px-3 py-1.5 text-xs' : 'px-3.5 py-2 text-sm',
        isOpen && 'wb-select-trigger-open',
        disabled && 'cursor-not-allowed bg-gray-100 opacity-60 dark:bg-dark-900'
      ]"
      @click="toggle"
      @keydown.down.prevent="openAndFocus(1)"
      @keydown.up.prevent="openAndFocus(-1)"
    >
      <span class="flex-1 truncate text-left">{{ selectedLabel }}</span>
      <ChevronDown
        class="h-4 w-4 shrink-0 text-gray-400 transition-transform duration-200 dark:text-dark-400"
        :class="isOpen && 'rotate-180'"
      />
    </button>

    <Teleport to="body">
      <Transition name="wb-select-drop">
        <div
          v-if="isOpen"
          ref="dropdownRef"
          class="wb-select-portal"
          :class="instanceId"
          :style="dropdownStyle"
          role="listbox"
          @click.stop
          @mousedown.stop
          @keydown="onKeyDown"
        >
          <div v-if="showSearch" class="wb-select-search">
            <Search class="h-3.5 w-3.5 shrink-0 text-gray-400" />
            <input
              ref="searchInputRef"
              v-model="query"
              type="text"
              :placeholder="searchPlaceholder"
              class="wb-select-search-input"
              @click.stop
            />
          </div>

          <div ref="listRef" class="wb-select-options">
            <template v-for="(opt, idx) in filteredOptions" :key="String(opt.value)">
              <div
                v-if="opt.dividerBefore && idx > 0"
                class="my-1 border-t border-gray-100 dark:border-dark-700"
              />
              <div
                v-if="opt.groupLabel"
                class="px-4 pb-1 pt-1 text-[11px] font-medium text-gray-400 dark:text-dark-400"
              >
                {{ opt.groupLabel }}
              </div>
              <div
                role="option"
                :aria-selected="opt.value === modelValue"
                class="wb-select-option"
                :class="[
                  opt.value === modelValue && 'wb-select-option-selected',
                  focusedIndex === idx && opt.value !== modelValue && 'bg-gray-100 dark:bg-dark-700'
                ]"
                @mouseenter="focusedIndex = idx"
                @click.stop="pick(opt)"
              >
                <span class="min-w-0 flex-1 truncate text-left">{{ opt.label }}</span>
                <Check
                  v-if="opt.value === modelValue"
                  class="h-4 w-4 shrink-0 text-primary-500"
                  :stroke-width="2.2"
                />
              </div>
            </template>

            <div v-if="!filteredOptions.length" class="px-4 py-6 text-center text-xs text-gray-400">
              无匹配选项
            </div>
          </div>
        </div>
      </Transition>
    </Teleport>
  </div>
</template>

<script setup lang="ts">
import { computed, nextTick, onMounted, onUnmounted, ref, watch } from 'vue'
import { ChevronDown, Check, Search } from 'lucide-vue-next'

export interface SelectOption {
  value: string | number | boolean
  label: string
  dividerBefore?: boolean
  groupLabel?: string
}

const props = withDefaults(
  defineProps<{
    modelValue: string | number | boolean
    options: SelectOption[]
    placeholder?: string
    searchable?: boolean | 'auto'
    searchPlaceholder?: string
    size?: 'md' | 'sm'
    disabled?: boolean
  }>(),
  {
    placeholder: '请选择...',
    searchable: 'auto',
    searchPlaceholder: '搜索...',
    size: 'md',
    disabled: false
  }
)

const emit = defineEmits<{
  'update:modelValue': [value: any]
  change: [value: any]
}>()

const instanceId = `wb-sel-${Math.random().toString(36).slice(2, 9)}`
const containerRef = ref<HTMLElement | null>(null)
const triggerRef = ref<HTMLElement | null>(null)
const dropdownRef = ref<HTMLElement | null>(null)
const searchInputRef = ref<HTMLInputElement | null>(null)
const listRef = ref<HTMLElement | null>(null)

const isOpen = ref(false)
const query = ref('')
const focusedIndex = ref(-1)
const dropdownStyle = ref<Record<string, string>>({})

const showSearch = computed(() => {
  if (props.searchable === true) return true
  if (props.searchable === false) return false
  return props.options.length >= 5
})

const selectedLabel = computed(() => {
  const hit = props.options.find((o) => o.value === props.modelValue)
  return hit ? hit.label : props.placeholder
})

const filteredOptions = computed(() => {
  const q = query.value.trim().toLowerCase()
  if (!q) return props.options
  return props.options.filter((o) => o.label.toLowerCase().includes(q))
})

function updatePosition() {
  const el = triggerRef.value
  if (!el) return
  const r = el.getBoundingClientRect()
  const vh = window.innerHeight
  const vw = window.innerWidth
  const estHeight = Math.min(440, filteredOptions.value.length * 40 + (showSearch.value ? 44 : 12))
  const spaceBelow = vh - r.bottom - 12
  const openUp = spaceBelow < estHeight && r.top > spaceBelow
  const minW = Math.max(r.width, 168)
  const left = Math.max(8, Math.min(r.left, vw - minW - 8))

  dropdownStyle.value = openUp
    ? {
        position: 'fixed',
        left: `${left}px`,
        bottom: `${vh - r.top + 6}px`,
        minWidth: `${minW}px`,
        maxWidth: `${Math.min(360, vw - 16)}px`,
        zIndex: '9999'
      }
    : {
        position: 'fixed',
        left: `${left}px`,
        top: `${r.bottom + 6}px`,
        minWidth: `${minW}px`,
        maxWidth: `${Math.min(360, vw - 16)}px`,
        zIndex: '9999'
      }
}

function toggle() {
  if (props.disabled) return
  isOpen.value = !isOpen.value
}

function openAndFocus(dir: number) {
  if (!isOpen.value) {
    isOpen.value = true
    return
  }
  moveFocus(dir)
}

function moveFocus(dir: number) {
  const len = filteredOptions.value.length
  if (!len) return
  focusedIndex.value = (focusedIndex.value + dir + len) % len
}

function pick(opt: SelectOption) {
  emit('update:modelValue', opt.value)
  emit('change', opt.value)
  isOpen.value = false
}

function onKeyDown(e: KeyboardEvent) {
  if (e.key === 'Escape') {
    isOpen.value = false
    triggerRef.value?.focus()
  } else if (e.key === 'ArrowDown') {
    e.preventDefault()
    moveFocus(1)
  } else if (e.key === 'ArrowUp') {
    e.preventDefault()
    moveFocus(-1)
  } else if (e.key === 'Enter' && focusedIndex.value >= 0) {
    e.preventDefault()
    const opt = filteredOptions.value[focusedIndex.value]
    if (opt) pick(opt)
  }
}

function handleDocClick(e: MouseEvent) {
  const t = e.target as HTMLElement | null
  if (!t || !isOpen.value) return
  if (t.closest(`.${instanceId}`) || containerRef.value?.contains(t)) return
  isOpen.value = false
}

watch(isOpen, (open) => {
  if (open) {
    query.value = ''
    focusedIndex.value = filteredOptions.value.findIndex((o) => o.value === props.modelValue)
    nextTick(() => {
      updatePosition()
      if (showSearch.value) searchInputRef.value?.focus()
    })
    window.addEventListener('resize', updatePosition)
    window.addEventListener('scroll', updatePosition, true)
  } else {
    window.removeEventListener('resize', updatePosition)
    window.removeEventListener('scroll', updatePosition, true)
  }
})

onMounted(() => {
  document.addEventListener('click', handleDocClick)
})

onUnmounted(() => {
  document.removeEventListener('click', handleDocClick)
  window.removeEventListener('resize', updatePosition)
  window.removeEventListener('scroll', updatePosition, true)
})
</script>

<style scoped>
.wb-select-trigger {
  @apply flex w-full items-center justify-between gap-2;
  @apply rounded-xl bg-white dark:bg-dark-800;
  @apply border border-gray-200 dark:border-dark-600;
  @apply text-gray-900 dark:text-gray-100;
  @apply transition-all duration-150;
  @apply hover:border-gray-300 dark:hover:border-dark-500;
  @apply focus:border-primary-500 focus:outline-none focus:ring-2 focus:ring-primary-500/30;
  @apply cursor-pointer;
}
.wb-select-trigger-open {
  @apply border-primary-500 ring-2 ring-primary-500/30;
}
</style>

<style>
.wb-select-portal {
  @apply overflow-hidden rounded-xl border border-gray-200 bg-white dark:border-dark-700 dark:bg-dark-800;
  @apply shadow-lg shadow-black/10 dark:shadow-black/35;
}
.wb-select-portal .wb-select-search {
  @apply flex items-center gap-2 border-b border-gray-100 px-3 py-2 dark:border-dark-700;
}
.wb-select-portal .wb-select-search-input {
  @apply min-w-0 flex-1 bg-transparent text-sm text-gray-900 placeholder:text-gray-400 focus:outline-none dark:text-gray-100 dark:placeholder:text-dark-400;
}
.wb-select-portal .wb-select-options {
  @apply max-h-96 overflow-y-auto py-1;
}
.wb-select-portal .wb-select-option {
  @apply flex cursor-pointer items-center justify-between gap-2 px-4 py-2 text-sm text-gray-700 transition-colors duration-100 hover:bg-gray-50 dark:text-gray-200 dark:hover:bg-dark-700;
}
.wb-select-portal .wb-select-option-selected {
  @apply bg-gray-100/90 font-medium text-primary-700 dark:bg-primary-900/25 dark:text-primary-300;
}
.wb-select-drop-enter-active,
.wb-select-drop-leave-active {
  transition: opacity 0.15s ease, transform 0.15s ease;
}
.wb-select-drop-enter-from,
.wb-select-drop-leave-to {
  opacity: 0;
  transform: translateY(-6px);
}
</style>
