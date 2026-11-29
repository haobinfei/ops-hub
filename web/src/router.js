import { createRouter, createWebHashHistory } from 'vue-router';
import { store, loadMe } from './lib/store';
import { DOMAINS } from './domains';

// 路由由域注册表生成：新增域不需要动这个文件。
const routes = [
  {
    path: '/login',
    name: 'login',
    component: () => import('./views/Login.vue'),
    meta: { public: true },
  },
  ...DOMAINS.map((d) => ({
    path: d.pattern,
    component: d.view,
    meta: { domain: d.key },
  })),
  { path: '/:pathMatch(.*)*', redirect: '/' },
];

const router = createRouter({ history: createWebHashHistory(), routes });

// 会话校验放在路由守卫里：刷新任何深链都会先确认一次身份。
router.beforeEach(async (to) => {
  if (to.meta.public) return true;
  if (!store.me) {
    const ok = await loadMe();
    if (!ok) return { name: 'login', query: { next: to.fullPath } };
  }
  return true;
});

export default router;
