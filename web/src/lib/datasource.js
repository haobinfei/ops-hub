// 数据入口的唯一出口。
//
// 作业域已经接了真实接口（返回 Promise），其余仍是示例数据。
// 约定：每个方法返回纯数据，不做权限过滤（过滤在视图/store 里用 can() 做）。
import { api } from './api';
import {
  APPROVALS, ALERTS, RELEASES, ASSETS, CLIENTS, CHANGES, ROLES, PEOPLE, INDEX,
} from '../data/mock';

export const ds = {
  approvals: () => [...APPROVALS],
  alerts: () => ALERTS,
  releases: () => RELEASES,
  assets: () => ASSETS,
  clients: () => CLIENTS,
  changes: () => CHANGES,
  roles: () => ROLES,
  people: () => PEOPLE,
  searchIndex: () => INDEX,

  // 作业域：走真实接口。作业是唯一「点一下会改变世界」的域，
  // 它必须接真后端，示例数据在这里没有意义（也是唯一不能靠 mock 演示的域）。
  jobs: () => api.listJobs().then((r) => r.jobs || []),
  jobTemplates: (all = false) =>
    api.listJobTemplates(all).then((r) => r.templates || []),
  createJobTemplate: (payload) => api.createJobTemplate(payload),
  toggleJobTemplate: (id, enabled) => api.patchJobTemplate(id, { enabled }),
  job: (id) => api.getJob(id),
  jobLogs: (id) => api.jobLogs(id).then((r) => r.lines || []),
  createJob: (payload) => api.createJob(payload),
  cancelJob: (id) => api.cancelJob(id),
  // 目标选择用：只保留在线 agent（离线的选了也跑不了，服务端也会拒）
  agents: () => api.listAgents().then((r) => r.agents || []),
};
