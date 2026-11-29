import { createRouter, createWebHashHistory } from 'vue-router';
import { store, loadMe } from './lib/store';

const routes = [
  { path: '/', name: 'home', component: () => import('./views/Home.vue') },
  { path: '/login', name: 'login', component: () => import('./views/Login.vue'), meta: { public: true } },
  { path: '/alert/:page?', component: () => import('./views/Alert.vue') },
  { path: '/job/:page?/:id?', component: () => import('./views/Job.vue') },
  { path: '/release/:page?', component: () => import('./views/Release.vue') },
  { path: '/asset/:page?', component: () => import('./views/Asset.vue') },
  { path: '/approve/:id?', component: () => import('./views/Approve.vue') },
  { path: '/iam/:tab?', component: () => import('./views/Iam.vue') },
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
