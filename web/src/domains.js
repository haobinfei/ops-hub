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
    // 订阅视图（PRD 02 · US-301~302）：研发/业务侧**只读**的「我受影响的故障」。
    //
    // 为什么是独立一个域，而不是塞进「工单」或「告警」的子页：
    //   - 权限档不同。这里只需要 `ticket:read`（+ 评论用的 ticket:comment），
    //     **不需要 alert:read**。塞进告警域的话，没有告警权限的研发根本进不去 ——
    //     而 E3 的目的正是"研发收到通知后要能点进去看，否则还是问运维"。
    //   - 只读。工单域有认领/解决/关闭等写操作，把只读视图放进去等于把
    //     "能不能写"和"要不要显示"混成一个判断。
    //
    // cap 用 ticket:read（不是 alert:read）：与后端 handleMyIncidents 的判权一致，
    // 两边不一致会出现"导航里看得见、点进去 403"这种最难查的错。
    key: 'my-incident', name: '我受影响的故障', path: '/my-incident', pattern: '/my-incident',
    icon: 'radar', group: 'domain', kind: 'service',
    cap: 'ticket:read', pages: [], view: () => import('./views/MyIncidents.vue'),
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
    // 规则中心（ADR 0003）：规则 / 因果全图 / 覆盖缺口 / 版本历史。
    // 编辑权 alert:write（与后端写接口判权一致）；域入口按 alert:write 可见。
    key: 'rules', name: '规则与收敛配置', path: '/rules', pattern: '/rules/:page?',
    icon: 'sliders-horizontal', group: 'admin', kind: 'service',
    cap: 'alert:write', pages: PAGES.rules, view: () => import('./views/Rules.vue'),
  },
  {
    // 排查手册（原「配置管理」；ADR 0005 收口为排查手册唯一入口）。
    // 页内保留可写的排查手册与只读的合并维度、根因调查运行期配置。
    // 权限沿用 iam:manage（与故障树同档）：能改配置的人才能改手册。
    key: 'config', name: '排查手册', path: '/config', pattern: '/config/:page?', icon: 'sliders-horizontal',
    group: 'admin', kind: 'service', cap: 'iam:manage', pages: PAGES.config,
    view: () => import('./views/Config.vue'),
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
