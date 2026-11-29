<script setup>
import { computed } from 'vue';
import { useRoute } from 'vue-router';
import Icon from './Icon.vue';
import { store, can } from '../lib/store';
import { SITES } from '../data/mock';

const route = useRoute();
const active = computed(() => route.path.split('/')[1] || 'home');

function badge(id) {
  if (id === 'approve') return store.approvals.filter((a) => can(a.cap)).length;
  if (id === 'alert') return can('alert:read') ? 2 : 0;
  return store.approvals.filter((a) => can(a.cap) && a.domain === id).length;
}

const domains = computed(() =>
  ['alert', 'job', 'release', 'asset'].filter((id) => can(SITES[id].cap)),
);
</script>

<template>
  <nav class="sidenav">
    <div class="navgrp">工作台</div>
    <RouterLink to="/" class="nav-item" :class="{ active: active === 'home' }">
      <Icon name="home" /><span>概览</span>
    </RouterLink>
    <RouterLink to="/approve" class="nav-item" :class="{ active: active === 'approve' }">
      <Icon name="inbox" /><span>审批</span>
      <span v-if="badge('approve')" class="nav-badge">{{ badge('approve') }}</span>
    </RouterLink>

    <div class="navgrp">运维域</div>
    <RouterLink
      v-for="id in domains"
      :key="id"
      :to="SITES[id].path"
      class="nav-item"
      :class="{ active: active === id }"
    >
      <Icon :name="id" /><span>{{ SITES[id].name }}</span>
      <span v-if="badge(id)" class="nav-badge" :class="{ hot: id === 'alert' }">{{ badge(id) }}</span>
    </RouterLink>

    <template v-if="can('iam:manage')">
      <div class="navgrp">管理</div>
      <RouterLink to="/iam" class="nav-item" :class="{ active: active === 'iam' }">
        <Icon name="shield" /><span>用户与权限</span>
      </RouterLink>
    </template>
  </nav>
</template>
