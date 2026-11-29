<script setup>
import { computed } from 'vue';
import { useRoute } from 'vue-router';
import PageHead from '../components/PageHead.vue';
import SubNav from '../components/SubNav.vue';
import TodoPanel from '../components/TodoPanel.vue';
import { PAGES, ASSETS } from '../data/mock';
import { can, toast } from '../lib/store';

const route = useRoute();
const pages = PAGES.asset;
const page = computed(() => pages.find((p) => p.k === (route.params.page || 'list')) || pages[0]);

function guard(cap, label) {
  if (!can(cap)) {
    toast(`缺少能力 ${cap}；接口层同样会拒绝`);
    return;
  }
  toast(`原型里没有接入${label}`);
}
</script>

<template>
  <div class="page">
    <PageHead title="资产" sub="谁拥有、依赖什么、最近什么时候动过">
      <template v-if="page.k === 'list'">
        <button class="btn ghost" :class="{ 'is-off': !can('asset:export') }" @click="guard('asset:export', '导出')">导出</button>
        <button class="btn ghost" :class="{ 'is-off': !can('asset:write') }" @click="guard('asset:write', '归属变更')">变更归属</button>
      </template>
    </PageHead>

    <SubNav site="asset" :pages="pages" :current="page.k" />

    <div v-if="page.done" class="card">
      <table>
        <thead>
          <tr><th>对象</th><th>环境</th><th>归属</th><th>规模</th><th>依赖</th><th>最近变更</th></tr>
        </thead>
        <tbody>
          <tr v-for="a in ASSETS" :key="a.n">
            <td><div class="cell-main">{{ a.n }}</div><div class="cell-sub">{{ a.k }}</div></td>
            <td class="dim">{{ a.env }}</td>
            <td class="dim">{{ a.own }}</td>
            <td class="dim">{{ a.in }}</td>
            <td class="dim mono" style="font-size:11.5px">{{ a.dep }}</td>
            <td class="dim">{{ a.ch }}</td>
          </tr>
        </tbody>
      </table>
    </div>
    <TodoPanel v-else :page="page" />
  </div>
</template>
