<script setup>
/**
 * 统一右侧抽屉：486px / max-width 94vw，头/体/脚三段，
 * 进出过渡 --t-base，遮罩点击与 Esc 都能关。
 */
import { useEsc } from '../lib/useEsc';

const props = defineProps({ open: { type: Boolean, default: false } });
const emit = defineEmits(['close']);

useEsc(() => props.open, () => emit('close'));
</script>

<template>
  <Transition name="dr">
    <div v-if="open" class="dr-root">
      <div class="dr-bg" @click="emit('close')" />
      <aside class="drawer" role="dialog" aria-modal="true" @click.stop>
        <header v-if="$slots.header"><slot name="header" /></header>
        <div class="dbody"><slot /></div>
        <footer v-if="$slots.footer"><slot name="footer" /></footer>
      </aside>
    </div>
  </Transition>
</template>
