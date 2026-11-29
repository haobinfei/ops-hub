<script setup>
import { computed } from 'vue';
import { useRoute } from 'vue-router';
import PageHead from '../components/PageHead.vue';
import SubNav from '../components/SubNav.vue';
import TodoPanel from '../components/TodoPanel.vue';
import StatusPill from '../components/StatusPill.vue';
import { PAGES, RELEASES } from '../data/mock';
import { can, toast } from '../lib/store';

const route = useRoute();
const pages = PAGES.release;
const page = computed(() => pages.find((p) => p.k === (route.params.page || 'list')) || pages[0]);

function create() {
  if (!can('release:create')) {
    toast('缺少能力 release:create；接口层同样会拒绝');
    return;
  }
  toast('原型里没有接入新建发布单');
}
</script>

<template>
  <div class="page">
    <PageHead title="效能" sub="发布单、版本、灰度节奏">
      <button
        v-if="page.k === 'list'"
        class="btn"
        :class="{ 'is-off': !can('release:create') }"
        @click="create"
      >
        新建发布单
      </button>
    </PageHead>

    <SubNav site="release" :pages="pages" :current="page.k" />

    <div v-if="page.done" class="card">
      <table>
        <thead>
          <tr><th>版本</th><th>应用</th><th>状态</th><th>阶段</th><th>负责人</th><th>更新</th></tr>
        </thead>
        <tbody>
          <tr v-for="r in RELEASES" :key="r.v + r.app">
            <td class="mono">{{ r.v }}</td>
            <td>{{ r.app }}</td>
            <td><StatusPill :state="r.st" /></td>
            <td class="dim">{{ r.sl }}</td>
            <td class="dim">{{ r.by }}</td>
            <td class="dim">{{ r.tm }}</td>
          </tr>
        </tbody>
      </table>
    </div>
    <TodoPanel v-else :page="page" />
  </div>
</template>
