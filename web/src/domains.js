// 域注册表：新增一个域只改这里 + 加一个 view 文件。
// 路由、侧栏、状态栏都从这份表推导，不再各写一份。
import { PAGES } from './data/mock';

export const DOMAINS = [
  {
    key: 'home', name: '概览', path: '/', pattern: '/', icon: 'home', group: 'workbench', kind: 'shell',
    cap: null, pages: [], view: () => import('./views/Home.vue'),
  },
  {
    key: 'ticket', name: '工单', path: '/ticket', pattern: '/ticket/:id?', icon: 'ticket', group: 'domain', kind: 'service',
    cap: 'ticket:read', pages: [], view: () => import('./views/Tickets.vue'),
  },
  {
    key: 'alert', name: '告警', path: '/alert', pattern: '/alert/:page?', icon: 'bell', group: 'domain', kind: 'service',
    cap: 'alert:read', pages: PAGES.alert, view: () => import('./views/Alert.vue'),
  },
  {
    key: 'job', name: '作业', path: '/job', pattern: '/job/:page?/:id?', icon: 'terminal', group: 'domain', kind: 'service',
    cap: 'job:read', pages: PAGES.job, view: () => import('./views/Job.vue'),
  },
  {
    key: 'release', name: '效能', path: '/release', pattern: '/release/:page?', icon: 'rocket', group: 'domain', kind: 'service',
    cap: 'release:read', pages: PAGES.release, view: () => import('./views/Release.vue'),
  },
  {
    key: 'service', name: '服务', path: '/service', pattern: '/service/:page?', icon: 'layers', group: 'domain', kind: 'service',
    cap: 'asset:read', pages: PAGES.service, view: () => import('./views/Service.vue'),
  },
  {
    key: 'asset', name: '资产', path: '/asset', pattern: '/asset/:page?', icon: 'server', group: 'domain', kind: 'service',
    cap: 'asset:read', pages: PAGES.asset, view: () => import('./views/Asset.vue'),
  },
  {
    key: 'iac', name: '基础设施', path: '/iac', pattern: '/iac/:page?/:id?', icon: 'cloud', group: 'domain', kind: 'service',
    cap: 'iac:read', pages: [
      // 工作区不再作为用户概念：它是 state 边界，属于内部实现。
      // 资源现状看「资源与拓扑」，发生过什么看「运行记录」。
      { k: 'resources', n: '资源与拓扑', done: true },
      { k: 'runs', n: '运行记录', done: true },
      { k: 'accounts', n: '云账号', done: true },
    ], view: () => import('./views/Iac.vue'),
  },
  {
    key: 'iam', name: '用户与权限', path: '/iam', pattern: '/iam/:tab?', icon: 'shield', group: 'admin', kind: 'shell',
    cap: 'iam:manage', pages: [], view: () => import('./views/Iam.vue'),
  },
  {
    key: 'fault-tree', name: '故障树', path: '/fault-tree', pattern: '/fault-tree', icon: 'git-branch', group: 'admin', kind: 'shell',
    cap: 'iam:manage', pages: [], view: () => import('./views/FaultTree.vue'),
  },
];

export const GROUPS = [
  { key: 'workbench', name: '工作台' },
  { key: 'domain', name: '运维域' },
  { key: 'admin', name: '管理' },
];

export const byKey = (key) => DOMAINS.find((d) => d.key === key) || null;

/** 当前路由属于哪个域（用于侧栏高亮与状态栏文案） */
export function domainOfPath(path) {
  const key = path.split('/')[1] || 'home';
  return byKey(key) || byKey('home');
}

/** 域内当前页（未指定时落到第一页） */
export function pageOf(domain, param) {
  if (!domain.pages.length) return null;
  return domain.pages.find((p) => p.k === (param || domain.pages[0].k)) || domain.pages[0];
}
