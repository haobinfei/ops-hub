<script setup>
// 全量使用 Lucide 图标：此处只做语义名到 Lucide 组件的映射，
// 调用方保持 <Icon name="..." /> 不变，不再维护任何手写 SVG path。
import { computed } from 'vue';
import {
  House, Bell, Terminal, Rocket, Server, Users, Shield, Inbox,
  Search, Ticket, Layers, Cloud, GitBranch,
  TriangleAlert, Lock, RefreshCw, Plus, Download, Settings,
  Radar, SlidersHorizontal, Sparkles,
} from '@lucide/vue';

const ICONS = {
  home: House,
  bell: Bell,
  terminal: Terminal,
  rocket: Rocket,
  server: Server,
  users: Users,
  shield: Shield,
  inbox: Inbox,
  search: Search,
  ticket: Ticket,
  layers: Layers,
  cloud: Cloud,
  'git-branch': GitBranch,
  alert: TriangleAlert,
  lock: Lock,
  refresh: RefreshCw,
  plus: Plus,
  download: Download,
  settings: Settings,
  // 订阅视图（US-301）：雷达 = "我关心的那片范围里有没有东西在动"，
  // 与告警的 bell（一条一条响）刻意区分开。
  radar: Radar,
  // 配置管理（#17）：滑杆 = "把写死的参数变成可见/可调的配置"。
  // 不用 settings（那个是齿轮，语义偏"应用设置"，容易与用户偏好混淆）。
  'sliders-horizontal': SlidersHorizontal,
  // 模型建议（#18）：闪光 = "机器给出的草稿，等人审"。
  // 不用灯泡（那是"提示/想法"，偏被动），也不用机器人（过于直白且不好看）。
  sparkles: Sparkles,
};

const props = defineProps({
  name: { type: String, required: true },
  size: { type: Number, default: 15 },
  strokeWidth: { type: Number, default: 1.6 },
});

const resolved = computed(() => ICONS[props.name] || null);
</script>

<template>
  <component :is="resolved" v-if="resolved" :size="size" :stroke-width="strokeWidth" />
</template>
