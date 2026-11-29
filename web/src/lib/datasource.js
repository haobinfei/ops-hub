// 数据入口的唯一出口。
//
// 现在全部返回示例数据；接后端时只改这个文件，视图一行都不用动。
// 约定：每个方法返回纯数据，不做权限过滤（过滤在视图/store 里用 can() 做）。
import {
  APPROVALS, ALERTS, JOBS, TPLS, RELEASES, ASSETS, CLIENTS, CHANGES, ROLES, PEOPLE, INDEX,
} from '../data/mock';

export const ds = {
  approvals: () => [...APPROVALS],
  alerts: () => ALERTS,
  jobs: () => JOBS,
  templates: () => TPLS,
  releases: () => RELEASES,
  assets: () => ASSETS,
  clients: () => CLIENTS,
  changes: () => CHANGES,
  roles: () => ROLES,
  people: () => PEOPLE,
  searchIndex: () => INDEX,
};
