import { reactive } from 'vue';
import { api } from './api';

export const store = reactive({
  me: null,          // { id, email, name, role }
  caps: [],          // 服务端下发的占位能力清单，用于渲染，不是权限边界
  booted: false,
  toasts: [],
  panels: { bell: false, user: false, search: false },
  drawerId: null,    // 审批抽屉
  approvals: [],     // 待审批，来自 /api/v1/approvals
  picked: [],        // 批量勾选
});

let toastSeq = 0;

export function toast(message, kind = '') {
  const id = ++toastSeq;
  store.toasts.push({ id, message, kind });
  setTimeout(() => {
    store.toasts = store.toasts.filter((t) => t.id !== id);
  }, 2400);
}

export function can(cap) {
  if (!cap) return true;
  if (store.caps.includes('*')) return true;
  return store.caps.includes(cap);
}

export function roleLabel() {
  return store.me?.role === 'admin' ? '管理员' : '成员';
}

export async function loadMe() {
  try {
    const data = await api.me();
    hydrateMe(data);
    store.booted = true;
    return true;
  } catch (err) {
    store.booted = true;
    return false;
  }
}

export function hydrateMe(data) {
  const u = data.user || {};
  store.me = {
    id: u.id,
    email: u.email,
    name: u.name || u.email || '未知用户',
    role: u.role || 'user',
  };
  store.caps = data.caps || [];
}

export function initials() {
  const name = store.me?.name || '?';
  return name.charAt(0).toUpperCase();
}

export async function logout() {
  try { await api.logout(); } catch { /* 忽略：本地照样跳登录页 */ }
  store.me = null;
  store.caps = [];
  location.href = '/login';
}

const CAP_DOMAIN = [
  ['job:', 'job', '作业'],
  ['release:', 'release', '效能'],
  ['asset:', 'asset', '资产'],
];

function domainOf(cap) {
  const hit = CAP_DOMAIN.find(([p]) => String(cap || '').startsWith(p));
  return hit ? { key: hit[1], label: hit[2] } : { key: 'other', label: '其它' };
}

export async function loadApprovals() {
  const data = await api.listApprovals();
  store.approvals = (data.approvals || []).map((a) => {
    const d = domainOf(a.cap);
    // ref 是审批单关联的对象 id（作业就是 run id）。服务端不存前端路由，
    // 所以链接在这里按域拼 —— 加新域时只改这一处。
    let go = '';
    if (d.key === 'job' && a.ref) go = '/job/runs/' + a.ref;
    return { ...a, domain: d.key, d: d.label, go };
  });
}

export function closePanels() {
  store.panels.bell = false;
  store.panels.user = false;
  store.panels.search = false;
}
