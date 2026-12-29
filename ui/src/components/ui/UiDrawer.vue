<script setup lang="ts">
import { nextTick, onBeforeUnmount, ref, watch } from 'vue'
import { X } from '@lucide/vue'
import { isTopModal, popModal, pushModal } from '@/stores/modalStack'

// Side sheet on desktop, bottom sheet on phones. Used for details and forms so
// the list stays in view and context is never lost behind a centered modal.
const props = withDefaults(defineProps<{ open: boolean; title?: string; subtitle?: string; width?: number; dismissible?: boolean }>(), {
  width: 480,
  dismissible: true,
})
const emit = defineEmits<{ close: [] }>()
const panel = ref<HTMLElement | null>(null)
const modalId = Symbol('UiDrawer')
let previous: Element | null = null

function onKey(event: KeyboardEvent) {
  if (!props.open || !isTopModal(modalId)) return
  if (event.key === 'Escape' && props.dismissible) {
    event.stopPropagation()
    emit('close')
  }
}
watch(
  () => props.open,
  async (open, wasOpen) => {
    if (open) {
      previous = document.activeElement
      pushModal(modalId)
      document.addEventListener('keydown', onKey)
      await nextTick()
      ;(panel.value?.querySelector<HTMLElement>('[autofocus]') || panel.value)?.focus({ preventScroll: true })
    } else if (wasOpen) {
      document.removeEventListener('keydown', onKey)
      popModal(modalId)
      if (previous instanceof HTMLElement) previous.focus({ preventScroll: true })
    }
  },
  { immediate: true },
)
onBeforeUnmount(() => {
  document.removeEventListener('keydown', onKey)
  if (props.open) popModal(modalId)
})
</script>

<template>
  <Teleport to="body">
    <Transition name="drawer">
      <div v-if="open" class="layer" @mousedown.self="dismissible && emit('close')">
        <aside ref="panel" class="drawer" role="dialog" aria-modal="true" :aria-label="title" tabindex="-1" :style="{ '--w': width + 'px' }">
          <header class="head">
            <div class="titles">
              <slot name="title"><h2>{{ title }}</h2></slot>
              <p v-if="subtitle" class="sub">{{ subtitle }}</p>
            </div>
            <slot name="actions" />
            <button v-if="dismissible" type="button" class="close" aria-label="关闭" @click="emit('close')"><X /></button>
          </header>
          <div class="body"><slot /></div>
          <footer v-if="$slots.footer" class="foot"><slot name="footer" /></footer>
        </aside>
      </div>
    </Transition>
  </Teleport>
</template>

<style scoped>
.layer { position: fixed; inset: 0; z-index: 100; background: var(--overlay); backdrop-filter: blur(5px); -webkit-backdrop-filter: blur(5px); }
.drawer {
  position: absolute;
  top: 12px;
  right: 12px;
  bottom: 12px;
  display: flex;
  flex-direction: column;
  width: min(var(--w), calc(100% - 24px));
  background: var(--bg-elev);
  border: 1px solid var(--border);
  border-radius: var(--radius-lg);
  box-shadow: var(--shadow);
  outline: none;
}
.head { display: flex; align-items: flex-start; gap: 10px; padding: 20px 20px 16px 24px; border-bottom: 1px solid var(--border); }
.titles { flex: 1; min-width: 0; }
.titles :deep(h2), h2 { margin: 0; font-size: 17px; font-weight: 700; letter-spacing: -0.02em; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.sub { margin: 3px 0 0; font-size: 12.5px; color: var(--text-3); }
.close { display: grid; place-items: center; width: 32px; height: 32px; border: 0; border-radius: 50%; background: var(--surface-2); color: var(--text-2); cursor: pointer; transition: background var(--dur) var(--ease), color var(--dur) var(--ease); }
.close:hover { background: var(--surface-hover); color: var(--text); }
.close svg { width: 16px; height: 16px; }
.body { flex: 1; overflow: auto; padding: 20px 24px 26px; overscroll-behavior: contain; }
.foot { display: flex; justify-content: flex-end; gap: 8px; padding: 14px 24px; border-top: 1px solid var(--border); background: var(--surface); border-radius: 0 0 var(--radius-lg) var(--radius-lg); }

.drawer-enter-active, .drawer-leave-active { transition: background 220ms var(--ease); }
.drawer-enter-active .drawer, .drawer-leave-active .drawer { transition: transform 280ms var(--ease), opacity 200ms var(--ease); }
.drawer-enter-from, .drawer-leave-to { background: transparent; }
.drawer-enter-from .drawer, .drawer-leave-to .drawer { transform: translateX(24px); opacity: 0; }

@media (max-width: 720px) {
  .drawer { top: auto; left: 0; right: 0; bottom: 0; width: 100%; max-height: 92vh; border-radius: 16px 16px 0 0; padding-bottom: env(safe-area-inset-bottom); }
  .drawer-enter-from .drawer, .drawer-leave-to .drawer { transform: translateY(32px); }
  .foot > :deep(*) { flex: 1; }
}
</style>
