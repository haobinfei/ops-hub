<script setup>
import { computed } from 'vue';
import { useRoute } from 'vue-router';
import { store, roleLabel, toast } from '../lib/store';
import { SITES } from '../data/mock';

const route = useRoute();
const site = computed(() => route.path.split('/')[1] || 'home');
const url = computed(() => 'https://ops.local' + (route.path === '/' ? '/' : route.path));
const siteLabel = computed(() => {
  if (site.value === 'home') return '壳内聚合页';
  if (site.value === 'iam' || site.value === 'approve') return '壳内模块 · 随壳发版';
  return (SITES[site.value]?.name || site.value) + '站 · 独立产物';
});

function reload() {
  location.reload();
}

async function copy() {
  try {
    await navigator.clipboard.writeText(url.value);
    toast('已复制 ' + url.value);
  } catch {
    toast(url.value);
  }
}
</script>

<template>
  <footer class="statusbar">
    <span class="whochip">{{ store.me?.name }} · {{ roleLabel() }}</span>
    <span class="url">{{ url }}</span>
    <span>·</span>
    <span>{{ siteLabel }}</span>
    <div class="sb-right">
      <span class="tiny">{{ route.path === '/' ? '根路径' : '深链可达' }}</span>
      <button class="btnxs" title="刷新浏览器，地址栏里的路径不变" @click="reload">刷新</button>
      <button class="btnxs" @click="copy">复制深链</button>
    </div>
  </footer>
</template>
