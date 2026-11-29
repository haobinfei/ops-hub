<script setup>
import { computed } from 'vue';
import { useRoute, useRouter } from 'vue-router';
import PageHead from '../components/PageHead.vue';
import SubNav from '../components/SubNav.vue';
import TodoPanel from '../components/TodoPanel.vue';
import { PAGES, ALERTS } from '../data/mock';
import { can, toast } from '../lib/store';

const route = useRoute();
const router = useRouter();
const pages = PAGES.alert;
const page = computed(() => pages.find((p) => p.k === (route.params.page || 'active')) || pages[0]);

const showSilence = computed(() => ['active', 'silence'].includes(page.value.k));

function silence() {
  if (!can('alert:silence')) {
    toast('缺少能力 alert:silence；接口层同样会拒绝');
    return;
  }
  toast('原型里没有接入静默表单');
}
</script>

<template>
  <div class="page">
    <PageHead title="告警" sub="规则在 Git 里，这里只负责看见和处置">
      <button
        v-if="showSilence"
        class="btn ghost"
        :class="{ 'is-off': !can('alert:silence') }"
        @click="silence"
      >
        新建静默
      </button>
    </PageHead>

    <SubNav site="alert" :pages="pages" :current="page.k" />

    <template v-if="page.done">
      <div class="card">
        <table>
          <thead>
            <tr><th>级别</th><th>告警</th><th>目标</th><th>持续</th><th></th></tr>
          </thead>
          <tbody>
            <tr v-for="a in ALERTS" :key="a.t">
              <td>
                <span class="pill" :class="a.lv === 'P1' ? 'bad' : a.lv === 'P2' ? 'warn' : 'idle'">{{ a.lv }}</span>
              </td>
              <td><div class="cell-main">{{ a.t }}</div></td>
              <td class="dim mono" style="font-size:11.5px">{{ a.tg }}</td>
              <td class="dim">{{ a.du }}</td>
              <td style="text-align:right">
                <button class="btn ghost sm" @click="router.push(a.go)">{{ a.act }}</button>
              </td>
            </tr>
          </tbody>
        </table>
      </div>
    </template>
    <TodoPanel v-else :page="page" />
  </div>
</template>
