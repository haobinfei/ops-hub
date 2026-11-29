<script setup>
import { onMounted, onUnmounted } from 'vue';
import TopBar from './components/TopBar.vue';
import SideNav from './components/SideNav.vue';
import StatusBar from './components/StatusBar.vue';
import ToastHost from './components/ToastHost.vue';
import ApprovalDrawer from './components/ApprovalDrawer.vue';
import { store, closePanels } from './lib/store';

// 点空白处收起所有浮层。搜索框和面板内部不处理。
function onDocClick(e) {
  if (e.target.closest('.gsearch') || e.target.closest('.panel') || e.target.closest('.drawer')) return;
  closePanels();
}
onMounted(() => document.addEventListener('click', onDocClick));
onUnmounted(() => document.removeEventListener('click', onDocClick));
</script>

<template>
  <div class="shell">
    <TopBar />
    <div class="body">
      <SideNav />
      <main class="stage">
        <RouterView :key="$route.fullPath" />
      </main>
    </div>
    <StatusBar />
    <ApprovalDrawer v-if="store.drawerId" />
    <ToastHost />
  </div>
</template>
