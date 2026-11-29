var SITES = {
  home:    {name:'概览', path:'/home'},
  alert:   {name:'告警', path:'/alert'},
  job:     {name:'作业', path:'/job'},
  release: {name:'效能', path:'/release'},
  asset:   {name:'资产', path:'/asset'},
  approve: {name:'审批', path:'/approve'},
  iam:     {name:'用户与权限', path:'/iam'}
};

var DOMAIN_CAP = {
  home:null, approve:null,
  alert:'alert:read', job:'job:read', release:'release:read', asset:'asset:read',
  iam:'iam:manage'
};

var DOMAINS = [
  {key:'alert', name:'告警', caps:[
    {c:'alert:read', d:'查看告警、规则与状态'},
    {c:'alert:silence', d:'新建静默、关闭告警'}
  ]},
  {key:'job', name:'作业', caps:[
    {c:'job:read', d:'查看模板与执行记录'},
    {c:'job:execute', d:'发起作业'},
    {c:'job:approve', d:'审批他人提交的作业'}
  ]},
  {key:'release', name:'效能', caps:[
    {c:'release:read', d:'查看发布单与灰度'},
    {c:'release:create', d:'创建发布单'},
    {c:'release:approve', d:'审批发布'}
  ]},
  {key:'asset', name:'资产', caps:[
    {c:'asset:read', d:'查看台账与依赖'},
    {c:'asset:export', d:'导出数据'},
    {c:'asset:write', d:'修改归属与标签'}
  ]},
  {key:'iam', name:'平台', caps:[
    {c:'iam:manage', d:'管理用户、角色与权限'},
    {c:'audit:read', d:'查看审计流水'}
  ]}
];

var ALL_CAPS = DOMAINS.reduce(function(acc, d){
  return acc.concat(d.caps.map(function(x){ return x.c; }));
}, []);

var CAP_DOMAIN = {};
DOMAINS.forEach(function(d){ d.caps.forEach(function(x){ CAP_DOMAIN[x.c] = d.key; }); });

var ROLES = [
  {id:'sre', name:'SRE', builtin:true, desc:'平台与中间件的全部能力，可审批高风险作业',
   caps: ALL_CAPS.slice(0)},
  {id:'oncall', name:'值班 oncall', builtin:true, desc:'能处置告警、执行常规作业，不参与审批',
   caps:['alert:read','alert:silence','job:read','job:execute','release:read','asset:read']},
  {id:'release', name:'发布工程师', builtin:true, desc:'负责发布单与灰度，作业域只读',
   caps:['alert:read','job:read','release:read','release:create','release:approve','asset:read']},
  {id:'audit', name:'只读审计', builtin:true, desc:'只读作业、效能、资产，不含告警域',
   caps:['job:read','release:read','asset:read','audit:read']}
];

var PEOPLE = [
  {id:'fei',  name:'费皓斌', avatar:'费', account:'fei.haobin', group:'sre',     roleId:'sre',     active:true,  last:'刚刚'},
  {id:'li',   name:'李维',   avatar:'李', account:'li.wei',     group:'sre',     roleId:'oncall',  active:true,  last:'26 分钟前'},
  {id:'wang', name:'王锐',   avatar:'王', account:'wang.rui',   group:'release', roleId:'release', active:true,  last:'1 小时前'},
  {id:'chen', name:'陈静',   avatar:'陈', account:'chen.jing',  group:'audit',   roleId:'audit',   active:true,  last:'昨天'},
  {id:'zhao', name:'赵磊',   avatar:'赵', account:'zhao.lei',   group:'sre',     roleId:'audit',   active:false, last:'3 天前'}
];

var CHANGES = [
  {t:'今天 15:12', who:'费皓斌', text:'把「王锐」从 SRE 调整为 发布工程师'},
  {t:'昨天 20:04', who:'费皓斌', text:'给角色「值班 oncall」移除 job:approve'},
  {t:'11-26 10:31', who:'李维', text:'新建角色「只读审计」'},
  {t:'11-26 10:28', who:'李维', text:'把「陈静」加入 只读审计'}
];

var PAGES = {
  alert: [
    {k:'active', n:'活跃告警', done:true},
    {k:'rules', n:'规则', d:[
      '规则清单：PromQL、for、阈值、所属业务组（只读，源在 alerting/rules/*.yaml）',
      '改动一律跳 Git / MR，这里不提供编辑入口',
      '每条规则最近 7 天的触发次数与误报标记',
      '规则与 runbook 的绑定关系'
    ]},
    {k:'silence', n:'静默', d:[
      '静默列表：匹配的 label、范围、到期时间、发起人',
      '到期自动解除，不留永久静默',
      '静默期间被抑制的告警条数（避免「静默把问题藏起来」）'
    ]},
    {k:'notify', n:'通知与值班', d:[
      '值班表：谁在 now、下一次交接时间',
      '路由规则：哪个业务组走哪个渠道（企微 / 电话 / 工单）',
      '升级策略与送达成功率'
    ]}
  ],
  job: [
    {k:'runs', n:'执行记录', done:true},
    {k:'library', n:'作业库', done:true},
    {k:'audit', n:'审计', d:[
      '谁、什么时候、对什么目标、参数是什么、退出码多少',
      '失败与中止的原因分类',
      '能不能重放：同样参数再执行一次会怎样'
    ]}
  ],
  release: [
    {k:'list', n:'发布单', done:true},
    {k:'canary', n:'灰度看板', d:[
      '5xx 比例、p99、样本数三条曲线，和阈值画在同一张图上',
      '观察窗剩余时间、当前流量比例',
      '判据不达标时的自动回滚入口'
    ]},
    {k:'history', n:'版本历史', d:[
      '版本时间线：谁发的、关联哪条 MR、合入了哪些 commit',
      '每个版本在各环境的当前状态',
      '回滚到任意历史版本的操作入口'
    ]},
    {k:'matrix', n:'应用矩阵', d:[
      '应用 × 环境 的网格，格子里是当前版本 + 健康度',
      '一眼看出哪个环境落后了几个版本',
      '跨环境差异对比（配置、镜像、副本）'
    ]}
  ],
  asset: [
    {k:'list', n:'服务台账', done:true},
    {k:'detail', n:'对象详情', d:[
      '实例列表：Pod / 主机 / 中间件实例，当前健康状态',
      '依赖上下游（谁调我、我调谁），点进去能跳',
      '最近 30 天的变更记录与负责人变更历史'
    ]},
    {k:'drift', n:'漂移对比', d:[
      '台账里写的 vs 集群里实际跑的，差在哪',
      '常见漂移：副本数、镜像 tag、配置项的键',
      '一键把台账对齐到实际，或反向修正'
    ]},
    {k:'lifecycle', n:'生命周期', d:[
      '新建服务的申请与必填项（owner、tier、容量预算）',
      '下线前的检查：还有没有调用方、有没有数据要保留',
      '归档后的只读视图'
    ]}
  ]
};

function subnav(site, seg){
  var pages = PAGES[site];
  if(!pages) return {html:'', page:null};
  var cur = seg[1] || pages[0].k;
  var page = pages.filter(function(p){ return p.k === cur; })[0] || pages[0];
  var html = '<div class="subnav">' + pages.map(function(p){
    return '<span class="subitem'+(p.k===page.k?' on':'')+'" data-go="'+site+'/'+p.k+'">'+p.n
      + (p.done ? '' : '<span class="tb">待建</span>') + '</span>';
  }).join('') + '</div>';
  return {html:html, page:page};
}

function todoBody(page){
  return '<div class="card tpanel">'
    + '<div style="display:flex;align-items:center;gap:8px"><span class="dtag">待建</span>'
    + '<span style="font-size:13px;font-weight:500">'+page.n+'</span></div>'
    + '<p class="tiny" style="margin-top:8px">这一页还不在原型里。按现在的设计，它至少要包含：</p>'
    + '<ul class="tlist">'+page.d.map(function(x){ return '<li>'+x+'</li>'; }).join('')+'</ul>'
    + '<div class="thint">先定这一页的字段和判定标准，再动手做 UI —— 否则做出来还要返工。</div>'
    + '</div>';
}

var CLIENTS = [
  {name:'运维中枢（壳）', clientId:'ops-shell', type:'public + PKCE',
   redirect:'https://ops.local/auth/callback', scopes:['openid','profile','groups','caps'], status:'active', last:'2 分钟前'},
  {name:'Grafana', clientId:'grafana', type:'confidential',
   redirect:'https://grafana.ops.local/login/generic_oauth', scopes:['openid','email','groups'], status:'active', last:'5 分钟前'},
  {name:'作业 CLI', clientId:'job-cli', type:'confidential',
   redirect:'http://127.0.0.1:8123/callback', scopes:['openid','caps'], status:'active', last:'1 小时前'},
  {name:'旧 Wiki', clientId:'wiki-legacy', type:'confidential',
   redirect:'http://wiki.ops.local/oauth2/callback', scopes:['openid','profile'], status:'disabled', last:'32 天前'}
];

// 当前登录用户由 authd 的 /api/v1/auth/me 填充。
// 注意：这里的 caps 只用于前端渲染导航与按钮；接口侧仍然独立校验，
// 前端拿到的清单不是权限边界。
var ME = { id:'', email:'', name:'加载中', role:'user', avatar:'·' };
var CAPS = [];

var state = { pm:{ tab:'users', roleId:'sre', draft:null } };

function me(){ return ME; }

function roleName(){
  return ME.role === 'admin' ? '管理员' : '成员';
}

function capsOf(){ return CAPS; }

function can(cap){
  if(!cap) return true;
  if(CAPS.indexOf('*') >= 0) return true;
  return CAPS.indexOf(cap) >= 0;
}

function applyMe(data){
  var u = data.user || {};
  var label = u.name || u.email || '未知用户';
  ME = {
    id: u.id, email: u.email, name: label,
    role: u.role || 'user', avatar: label.charAt(0)
  };
  CAPS = data.caps || [];
}

function bindBtn(label, cap, cls){
  var ok = can(cap);
  return '<button class="btn '+(cls||'')+(ok?'':' is-off')+'" data-need="'+cap+'" title="'+(ok?'':'缺少能力 '+cap)+'">'+label+'</button>';
}

var ICONS = {
  home:'<path d="M2.8 7.2 8 3.2l5.2 4v5.3a1 1 0 0 1-1 1H3.8a1 1 0 0 1-1-1z"/>',
  bell:'<path d="M4 6.9a4 4 0 0 1 8 0c0 2.5.7 3.4 1.1 3.8H2.9C3.3 10.3 4 9.4 4 6.9z"/><path d="M6.5 12.4a1.6 1.6 0 0 0 3 0"/>',
  terminal:'<rect x="2.6" y="3.2" width="10.8" height="9.6" rx="1.4"/><path d="M5.2 6.4 6.8 8l-1.6 1.6M8.8 9.8h2"/>',
  rocket:'<path d="M8 2.4 12.6 6 8 9.6 3.4 6z"/><path d="M3.4 9.6 8 13.2l4.6-3.6"/>',
  server:'<rect x="2.8" y="3.4" width="10.4" height="3.6" rx="1"/><rect x="2.8" y="9" width="10.4" height="3.6" rx="1"/><circle cx="5" cy="5.2" r=".55"/><circle cx="5" cy="10.8" r=".55"/>',
  users:'<circle cx="6" cy="5.6" r="2.2"/><path d="M2.4 12.4c0-2 1.6-3.4 3.6-3.4s3.6 1.4 3.6 3.4"/><path d="M10.6 4.2a2.2 2.2 0 0 1 0 4.2"/><path d="M12 12.4c0-1.4-.5-2.5-1.5-3.1"/>',
  shield:'<path d="M8 2.4 13 4.1v4.2c0 2.6-1.9 4.4-5 5.3-3.1-.9-5-2.7-5-5.3V4.1z"/><path d="M5.9 8.1 7.4 9.6l2.9-2.9"/>',
  inbox:'<path d="M2.8 9.4 4.5 3.6h7l1.7 5.8v2.5a1 1 0 0 1-1 1H3.8a1 1 0 0 1-1-1z"/><path d="M2.8 9.4h3l.8 1.5h2.8l.8-1.5h3"/>'
};

function icon(n){
  return '<svg viewBox="0 0 16 16" width="15" height="15" fill="none" stroke="currentColor" stroke-width="1.4" stroke-linecap="round" stroke-linejoin="round">'+ICONS[n]+'</svg>';
}

var ALERTS = [
  {lv:'P1', t:'serving p99 5xx 比例 2.3%', tg:'serving-next', du:'6 分钟', act:'去作业', go:'job/library'},
  {lv:'P1', t:'PG 连接数 174 / 200（87%）', tg:'pg-ha-primary', du:'12 分钟', act:'连接池自检', go:'job/library'},
  {lv:'P2', t:'Loki 丢弃日志突增', tg:'obs', du:'18 分钟', act:'看日志', go:'alert'},
  {lv:'P3', t:'证书 21 天后到期', tg:'*.ss-vip.cn', du:'2 小时', act:'建工单', go:'asset'}
];

var JOBS = [
  {id:1025, name:'清 Redis 缓存', tg:'redis-0', st:'pending', by:'王锐', du:'—', at:'15:20', apr:'—',
   reason:'大促预热，清掉旧 session 前缀。',
   params:[['实例','redis-0'],['前缀','session:'],['dry-run','是']], logs:[]},
  {id:1024, name:'PG 表 VACUUM', tg:'pg-ha', st:'ok', by:'费皓斌', du:'1m 12s', at:'14:02', apr:'—',
   reason:'对账耗时从 19s 涨到 60s，先回收死元组。',
   params:[['数据库','appdb'],['表','public.orders'],['ANALYZE','是']],
   logs:[['info','连接 pg-ha-primary / appdb'],
         ['run','VACUUM (ANALYZE) public.orders'],
         ['run','扫描 1,284,331 行，死元组 214,882'],
         ['ok','回收 1.2GB，统计信息已更新'],
         ['ok','作业结束，退出码 0']]},
  {id:1023, name:'清 Redis 缓存', tg:'redis-0', st:'run', by:'费皓斌', du:'—', at:'15:18', apr:'李维',
   reason:'测试环境验证过，清理测试账号残留的 session。',
   params:[['实例','redis-0'],['前缀','session:'],['dry-run','否']],
   logs:[['info','连接 redis-0 (10.43.12.7:6379)'],
         ['run','SCAN MATCH session:* → 命中 8,204 keys'],
         ['run','批次 4/9 已删除 3,600 keys']]},
  {id:1022, name:'调整副本数', tg:'serving-next', st:'pending', by:'李维', du:'—', at:'15:10', apr:'—',
   reason:'压测要跑 500 并发，绿侧先加一个副本。',
   params:[['目标','serving-next'],['副本数','3']], logs:[]},
  {id:1020, name:'PG 逻辑备份', tg:'pg-ha', st:'bad', by:'费皓斌', du:'3m 05s', at:'08:40', apr:'—',
   reason:'每日例行备份。',
   params:[['数据库','appdb'],['保留天数','7']],
   logs:[['info','开始 pg_dump appdb'],
         ['run','已导出 42%'],
         ['err','上传对象存储失败：connection reset by peer'],
         ['err','重试 3 次后仍失败，退出码 1']]}
];

var TPLS = [
  {n:'PG 表 VACUUM', d:'回收死元组，对账慢了先跑这个', r:'low', tag:'低风险'},
  {n:'建索引（CONCURRENTLY）', d:'在线建索引，不锁表，需审批', r:'mid', tag:'中风险'},
  {n:'清 Redis 缓存', d:'按前缀删除，必须双人审批', r:'high', tag:'高风险'},
  {n:'调整副本数', d:'写 Git 改副本，注意池子乘积', r:'high', tag:'高风险'},
  {n:'滚动重启', d:'restartedAt 属于 drift，窗口是两段', r:'high', tag:'高风险'},
  {n:'清理已完成 Job', d:'清掉 Completed / Failed 的 Job', r:'low', tag:'低风险'}
];

var RELEASES = [
  {v:'v1.8.3', app:'serving-next', st:'run', sl:'灰度 10% 观察中', by:'费皓斌', tm:'21 分钟'},
  {v:'v1.9.0', app:'home-edge', st:'warn', sl:'待审批', by:'王锐', tm:'1 小时'},
  {v:'v1.8.2', app:'serving', st:'ok', sl:'已完成', by:'李维', tm:'昨天'},
  {v:'v1.7.9', app:'home-edge', st:'bad', sl:'已回滚', by:'王锐', tm:'2 天前'}
];

var ASSETS = [
  {n:'serving', k:'服务', env:'k8s-test', own:'费皓斌', in:'3 实例', dep:'pg-ha, redis-0', ch:'12 分钟前'},
  {n:'pg-ha', k:'中间件', env:'本地集群', own:'李维', in:'1 主 1 备', dep:'—', ch:'今天 14:02'},
  {n:'redis-0', k:'中间件', env:'本地集群', own:'李维', in:'1 实例', dep:'—', ch:'昨天'},
  {n:'home-edge', k:'服务', env:'k8s-test', own:'王锐', in:'2 实例', dep:'pg-ha', ch:'3 天前'},
  {n:'gitops', k:'平台组件', env:'本地集群', own:'费皓斌', in:'—', dep:'—', ch:'8 分钟前'}
];

var APPROVALS = [
  {id:'AP-2211', d:'作业', domain:'job', cap:'job:approve', go:'job/runs/1022',
   t:'调整副本数 · serving-next', by:'李维', wait:27, sla:30, risk:'high',
   s:'李维 发起 · 等待 27 分钟',
   reason:'压测要跑 500 并发，绿侧先加一个副本。',
   impact:'绿侧 2 → 3 副本，连接池 3 × 101 = 303，超过 PG 的 max_connections(200)',
   params:[{k:'目标', v:'serving-next', def:'serving'}, {k:'副本数', v:'3', def:'2'}],
   hist:{n:6, ok:5, avg:'42s', note:'上一次未同步调 PG 参数，连接被拒，5 分钟后恢复'}},

  {id:'AP-2210', d:'作业', domain:'job', cap:'job:approve', go:'job/runs/1025',
   t:'清 Redis 缓存 · redis-0', by:'王锐', wait:22, sla:30, risk:'high',
   s:'王锐 发起 · 等待 22 分钟',
   reason:'大促预热，清掉旧 session 前缀，预计释放 8200 个 key。',
   impact:'按 session: 前缀删除 8204 个 key，redis-0 上的用户会被踢下线重新登录',
   params:[{k:'实例', v:'redis-0', def:'redis-0'}, {k:'前缀', v:'session:', def:'（空）'}, {k:'dry-run', v:'否', def:'是'}],
   hist:{n:9, ok:9, avg:'12s', note:'近 30 天无事故'}},

  {id:'AP-2209', d:'效能', domain:'release', cap:'release:approve', go:'release',
   t:'v1.9.0 home-edge · 升主侧', by:'王锐', wait:68, sla:60, risk:'mid',
   s:'王锐 发起 · 等待 68 分钟',
   reason:'绿侧观察 40 分钟，5xx 0.02%，p99 210ms，判据全过。',
   impact:'主侧 100% 流量切到 v1.9.0，旧版本保留 30 分钟可回滚',
   params:[{k:'版本', v:'v1.9.0', def:'v1.8.7'}, {k:'目标', v:'serving', def:'serving-next'}],
   hist:{n:12, ok:11, avg:'—', note:'1 次回滚：v1.8.4 因 5xx 超阈值'}},

  {id:'AP-2208', d:'资产', domain:'asset', cap:'asset:write', go:'asset',
   t:'pg-ha 归属变更', by:'王锐', wait:180, sla:240, risk:'low',
   s:'王锐 → 李维 · 等待 3 小时',
   reason:'李维接手中间件，把 owner 从王锐转给李维。',
   impact:'只改台账里的 owner 字段，不影响运行中的实例',
   params:[{k:'对象', v:'pg-ha', def:'（空）'}, {k:'owner', v:'李维', def:'王锐'}],
   hist:{n:3, ok:3, avg:'—', note:'归属变更不影响可用性'}},

  {id:'AP-2207', d:'作业', domain:'job', cap:'job:approve', go:'job/runs',
   t:'清理已完成 Job · fault-demo', by:'定时任务', wait:4, sla:60, risk:'low',
   s:'定时任务 · 等待 4 分钟',
   reason:'每日清理，保留最近 3 个。',
   impact:'删除 fault-demo 下 12 个 Completed 状态的 Job，不影响运行中的',
   params:[{k:'命名空间', v:'fault-demo', def:'（空）'}, {k:'保留', v:'3', def:'3'}],
   hist:{n:30, ok:30, avg:'11s', note:'同类作业从未失败'}},

  {id:'AP-2206', d:'作业', domain:'job', cap:'job:approve', go:'job/runs',
   t:'清理已完成 Job · obs', by:'定时任务', wait:4, sla:60, risk:'low',
   s:'定时任务 · 等待 4 分钟',
   reason:'每日清理，保留最近 3 个。',
   impact:'删除 obs 下 7 个 Completed 状态的 Job',
   params:[{k:'命名空间', v:'obs', def:'（空）'}, {k:'保留', v:'3', def:'3'}],
   hist:{n:30, ok:29, avg:'9s', note:'1 次超时，重跑成功'}}
];

function todosFor(){
  return APPROVALS.filter(function(t){ return can(t.cap); });
}

var INDEX = [
  {d:'告警', t:'serving p99 5xx 比例 2.3%', s:'P1 · serving-next · 6 分钟', go:'alert'},
  {d:'告警', t:'PG 连接数 87%', s:'P1 · pg-ha-primary · 12 分钟', go:'alert'},
  {d:'告警', t:'证书 21 天后到期', s:'P3 · *.ss-vip.cn', go:'alert'},
  {d:'作业', t:'PG 表 VACUUM', s:'模板 · pg-ha · 低风险', go:'job/library'},
  {d:'作业', t:'#1024 PG 表 VACUUM', s:'成功 · 费皓斌 · 1m 12s', go:'job/runs/1024'},
  {d:'作业', t:'滚动重启', s:'模板 · 高风险 · 需双人审批', go:'job/library'},
  {d:'效能', t:'v1.8.3 serving-next', s:'灰度 10% 观察中', go:'release'},
  {d:'效能', t:'v1.9.0 home-edge', s:'待审批 · 王锐', go:'release'},
  {d:'资产', t:'serving', s:'服务 · k8s-test · owner 费皓斌', go:'asset'},
  {d:'资产', t:'pg-ha', s:'中间件 · 本地集群 · owner 李维', go:'asset'},
  {d:'资产', t:'redis-0', s:'中间件 · 本地集群 · owner 李维', go:'asset'}
];

function route(){
  var h = (location.hash || '').replace(/^#\/?/, '');
  return h ? h.split('/') : ['home'];
}

function go(p){
  var target = '#/' + p;
  if(location.hash === target) render();
  else location.hash = target;
}

function pill(st){
  var m = {ok:['ok','成功'], run:['run','进行中'], warn:['warn','待审批'], bad:['bad','失败'], pending:['warn','待审批'], idle:['idle','已结束']};
  var v = m[st] || m.idle;
  return '<span class="pill '+v[0]+'">'+v[1]+'</span>';
}

function navBadge(id){
  if(id === 'approve') return todosFor().length;
  if(id === 'alert') return can('alert:read') ? 2 : 0;
  return todosFor().filter(function(t){ return t.domain === id; }).length;
}

function navItem(id, active){
  if(!can(DOMAIN_CAP[id])) return '';
  var badge = navBadge(id);
  var hot = id === 'alert' ? ' hot' : '';
  return '<div class="nav-item'+(active===id?' active':'')+'" data-go="'+id+'">'
    + icon(id) + '<span>'+SITES[id].name+'</span>'
    + (badge ? '<span class="nav-badge'+hot+'">'+badge+'</span>' : '')
    + '</div>';
}

function renderNav(active){
  var admin = can('iam:manage') ? ('<div class="navgrp">管理</div>' + navItem('iam', active)) : '';
  document.getElementById('sidenav').innerHTML =
    '<div class="navgrp">工作台</div>' + navItem('home', active) + navItem('approve', active) +
    '<div class="navgrp">运维域</div>' +
    navItem('alert', active) + navItem('job', active) + navItem('release', active) + navItem('asset', active) +
    admin;
}

function head(title, sub, acts){
  return '<div class="pagehead"><div class="t1"><h1>'+title+'</h1>'+(sub?'<p>'+sub+'</p>':'')+'</div>'
    + '<div class="acts">'+(acts||'')+'</div></div>';
}

function stat(k, v, d){
  return '<div class="card stat"><div class="k">'+k+'</div><div class="v">'+v+'</div><div class="d">'+(d||'')+'</div></div>';
}

function esc(s){
  return String(s).replace(/&/g,'&amp;').replace(/</g,'&lt;').replace(/>/g,'&gt;').replace(/"/g,'&quot;');
}

function riskChip(r){
  var m = {low:['low','低'], mid:['mid','中'], high:['high','高']};
  var v = m[r] || m.low;
  return '<span class="risk risk-'+v[0]+'">'+v[1]+'</span>';
}

function apprList(){
  return APPROVALS.filter(function(a){ return can(a.cap); });
}

function viewApprovals(){
  var list = apprList();
  if(!list.length){
    return head('审批', '跨 4 个域的待决策，一处收口', '')
      + '<div class="card tpanel"><div style="font-size:13px;font-weight:500">没有待你决策的单子</div>'
      + '<p class="tiny" style="margin-top:6px">列表按能力清单过滤。当前身份没有 job:approve / release:approve / asset:write 中的任何一项。</p>'
      + '<div class="thint">审批人由模板声明（比如 pg-owner）解析出来，不是发起人手挑的。</div></div>';
  }

  var sel = state.apprSel || [];
  var bar = sel.length ? ('<div class="batchbar">已选 <b>'+sel.length+'</b> 项（均为非高风险）'
    + '<div class="sb2"><button class="btn ghost sm" data-act="clear-sel">取消选择</button>'
    + '<button class="btn sm" data-act="batch-approve">批量通过</button></div></div>') : '';

  var rows = list.map(function(a){
    var picked = sel.indexOf(a.id) >= 0;
    var late = a.wait > a.sla;
    return '<tr class="'+(picked?'picked':'')+'" data-appr="'+a.id+'">'
      + '<td style="width:30px">'+(a.risk === 'high'
          ? '<span class="tiny" title="高风险不可批量">—</span>'
          : '<input type="checkbox" class="selbox" data-pick="'+a.id+'"'+(picked?' checked':'')+'>')
      + '</td>'
      + '<td><span class="dtag">'+a.d+'</span></td>'
      + '<td><div class="cell-main">'+a.t+'</div><div class="cell-sub mono">'+a.id+'</div></td>'
      + '<td>'+riskChip(a.risk)+'</td>'
      + '<td class="dim"><div class="appimp" title="'+esc(a.impact)+'">'+a.impact+'</div></td>'
      + '<td class="'+(late?'':'dim')+'"'+(late?' style="color:var(--danger)"':'')+'>'+a.wait+' 分钟</td>'
      + '<td class="dim">'+a.by+'</td></tr>';
  }).join('');

  return head('审批', '跨 4 个域的待决策，一处收口', '<span class="tiny">高风险逐个 · 低风险可批量</span>')
    + bar
    + '<div class="card"><table><thead><tr><th></th><th>域</th><th>对象</th><th>风险</th><th>影响面</th><th>等待</th><th>申请人</th></tr></thead><tbody>'+rows+'</tbody></table></div>'
    + '<p class="tiny" style="margin-top:10px">点一行看参数快照与同类历史 —— 只有需要深挖时才跳去站点。</p>';
}

function openApproval(id){
  var a = APPROVALS.filter(function(x){ return x.id === id; })[0];
  if(!a) return;

  var params = a.params.map(function(p){
    var changed = p.def !== undefined && p.v !== p.def;
    return '<tr class="'+(changed?'chg':'')+'"><td>'+p.k+'</td><td class="mono">'+esc(p.v)
      + (changed ? '<span class="chgmark">默认 '+esc(p.def)+'</span>' : '') + '</td></tr>';
  }).join('');

  var h = a.hist;
  var rate = Math.round(h.ok / h.n * 100);

  document.getElementById('drawer-root').innerHTML =
    '<div class="dr-bg" data-act="close-drawer"></div>'
    + '<aside class="drawer">'
    + '<header><div style="display:flex;align-items:center;gap:8px;margin-bottom:5px">'
    + '<span class="dtag">'+a.d+'</span>'+riskChip(a.risk)+'<span class="tiny mono">'+a.id+'</span></div>'
    + '<h2>'+a.t+'</h2><p>'+a.by+' 发起 · 已等 '+a.wait+' 分钟 · SLA '+a.sla+' 分钟</p></header>'
    + '<div class="dbody">'
    + '<div class="dsec"><h3>申请原因</h3><div style="font-size:12.5px;line-height:1.7">'+esc(a.reason)+'</div></div>'
    + '<div class="dsec"><h3>参数快照<span class="tiny">高亮项与默认值不同</span></h3>'
    + '<table class="ptab">'+params+'</table></div>'
    + '<div class="dsec"><h3>影响面</h3><div class="dnote '+(a.risk==='high'?'warn':'ok')+'">'+a.impact+'</div></div>'
    + '<div class="dsec"><h3>同类历史</h3><div class="hstats">'
    + '<div><b>'+h.ok+'/'+h.n+'</b>成功</div><div><b>'+rate+'%</b>成功率</div><div><b>'+h.avg+'</b>平均耗时</div></div>'
    + '<p class="tiny" style="margin-top:8px">'+h.note+'</p></div>'
    + '<div class="dsec"><h3>审批意见<span class="tiny">驳回必填，至少 4 个字</span></h3>'
    + '<textarea id="appr-note" placeholder="写清判断依据，会进入审计"></textarea></div>'
    + '</div>'
    + '<footer><button class="btn ghost sm" data-go="'+a.go+'">去'+a.d+'站看</button>'
    + '<div class="right">'
    + '<button class="btn ghost sm" data-act="appr-reject" data-id="'+a.id+'">驳回</button>'
    + '<button class="btn sm" data-act="appr-approve" data-id="'+a.id+'">通过</button>'
    + '</div></footer></aside>';
}

function closeDrawer(){
  var root = document.getElementById('drawer-root');
  if(root) root.innerHTML = '';
}

function decideAppr(id, ok){
  var a = APPROVALS.filter(function(x){ return x.id === id; })[0];
  if(!a) return;
  var noteEl = document.getElementById('appr-note');
  var note = noteEl ? noteEl.value : '';
  if(!ok && note.trim().length < 4){ toast('驳回要写清原因，至少 4 个字'); return; }
  APPROVALS.splice(APPROVALS.indexOf(a), 1);
  state.apprSel = (state.apprSel || []).filter(function(x){ return x !== id; });
  closeDrawer();
  render();
  toast(ok ? ('已通过 ' + a.id + '，' + a.by + ' 会收到通知') : ('已驳回 ' + a.id));
}

function batchApprove(){
  var sel = state.apprSel || [];
  if(!sel.length) return;
  var n = 0;
  sel.slice().forEach(function(id){
    var a = APPROVALS.filter(function(x){ return x.id === id; })[0];
    if(a && a.risk !== 'high'){ APPROVALS.splice(APPROVALS.indexOf(a), 1); n++; }
  });
  state.apprSel = [];
  render();
  toast('已批量通过 ' + n + ' 项');
}

function togglePick(id, on){
  state.apprSel = state.apprSel || [];
  if(on){ if(state.apprSel.indexOf(id) < 0) state.apprSel.push(id); }
  else state.apprSel = state.apprSel.filter(function(x){ return x !== id; });
  render();
}

function viewHome(){
  var mine = todosFor(me());
  var doms = {};
  mine.forEach(function(t){ doms[t.domain] = 1; });
  var tasks = mine.length ? mine.slice(0, 4).map(function(t){
    return '<div class="taskrow"><span class="dtag">'+t.d+'</span>'
      + '<div><div class="tt">'+t.t+'</div><div class="ts">'+t.s+'</div></div>'
      + '<button class="btn ghost sm go" data-appr="'+t.id+'">去看</button></div>';
  }).join('') : '<div class="taskrow"><div class="ts">当前身份没有待办。你的能力清单里没有审批类权限。</div></div>';

  var canAlert = can('alert:read');
  var alertCard = '';
  if(canAlert){
    var alerts = ALERTS.slice(0, 3).map(function(a){
      return '<div class="taskrow"><span class="dtag" style="color:var(--danger);border-color:#E8C4C4">'+a.lv+'</span>'
        + '<div><div class="tt">'+a.t+'</div><div class="ts">'+a.tg+' · 持续 '+a.du+'</div></div>'
        + '<button class="btn ghost sm go" data-go="'+a.go+'">'+a.act+'</button></div>';
    }).join('');
    alertCard = '<div class="card"><div class="sec"><h2>活跃告警</h2><a data-go="alert">全部</a></div>'+alerts+'</div>';
  }

  var acts = canAlert ? '<button class="btn ghost" data-go="alert">看活跃告警</button>' : '';

  return head('概览', '四个域的今天，收在一个页面上', acts)
    + '<div class="stats">'
    + stat('活跃告警', canAlert ? '3' : '—', canAlert ? '1 条 P1 持续 12 分钟' : '无 alert:read，不可见')
    + stat('今日作业', '12', '成功 10 · 待审批 2')
    + stat('灰度中', '1', 'serving-next v1.8.3 · 10%')
    + stat('待我处理', mine.length, mine.length ? '跨 ' + Object.keys(doms).length + ' 个域' : '无审批类权限')
    + '</div>'
    + '<div class="grid2"'+(canAlert ? '' : ' style="grid-template-columns:1fr"')+'>'
    + '<div class="card"><div class="sec"><h2>待我处理</h2><a data-go="approve">全部 '+mine.length+' 条</a></div>'+tasks+'</div>'
    + alertCard
    + '</div>';
}

function viewAlert(seg){
  var s = subnav('alert', seg);
  var acts = (s.page.k === 'active' || s.page.k === 'silence') ? bindBtn('新建静默','alert:silence','ghost') : '';
  var top = head('告警', '规则在 Git 里，这里只负责看见和处置', acts);
  if(!s.page.done) return top + s.html + todoBody(s.page);

  var rows = ALERTS.map(function(a){
    var cls = a.lv === 'P1' ? 'bad' : (a.lv === 'P2' ? 'warn' : 'idle');
    return '<tr><td><span class="pill '+cls+'">'+a.lv+'</span></td>'
      + '<td><div class="cell-main">'+a.t+'</div></td>'
      + '<td class="dim mono" style="font-size:11.5px">'+a.tg+'</td>'
      + '<td class="dim">'+a.du+'</td>'
      + '<td style="text-align:right"><button class="btn ghost sm" data-go="'+a.go+'">'+a.act+'</button></td></tr>';
  }).join('');

  return top + s.html
    + '<div class="card"><table><thead><tr><th>级别</th><th>告警</th><th>目标</th><th>持续</th><th></th></tr></thead><tbody>'+rows+'</tbody></table></div>';
}

function runSteps(st){
  var order = ['提交','审批','排队','执行','完成'];
  var idx = 0, err = -1;
  if(st === 'pending') idx = 1;
  else if(st === 'run') idx = 3;
  else if(st === 'ok') idx = 5;
  else if(st === 'bad'){ idx = 3; err = 3; }
  return order.map(function(n, i){
    return {n:n, cls: i < idx ? 'done' : (i === idx ? (err === i ? 'err' : 'cur') : '')};
  });
}

function runBody(id){
  var j = JOBS.filter(function(x){ return String(x.id) === String(id); })[0];
  if(!j){
    return '<span class="backlink" data-go="job/runs">← 返回执行记录</span>'
      + '<div class="card tpanel"><div style="font-size:13px;font-weight:500">没有这条执行记录</div>'
      + '<p class="tiny" style="margin-top:6px">#'+esc(id)+' 可能已被清理，或者链接已经过期。</p></div>';
  }

  var logs = j.logs.length
    ? j.logs.map(function(l){
        return '<div class="ln"><span class="lv lv-'+l[0]+'">'+l[0].toUpperCase()+'</span><span class="msg">'+esc(l[1])+'</span></div>';
      }).join('')
    : '<div class="ln"><span class="msg" style="color:#9A978E">'+(j.st === 'pending' ? '等待审批，尚未开始执行' : '暂无日志')+'</span></div>';

  var params = j.params.map(function(p){
    return '<tr><td>'+p[0]+'</td><td class="mono">'+esc(p[1])+'</td></tr>';
  }).join('');

  var steps = runSteps(j.st).map(function(s){
    return '<div class="tl '+s.cls+'"><div class="line"></div><div class="dot"></div><div class="tx">'+s.n+'</div></div>';
  }).join('');

  var acts = '';
  if(j.st === 'pending') acts = '<button class="btn sm" data-go="approve">去审批</button>';
  else if(j.st === 'run') acts = '<button class="btn ghost sm" data-act="noop">中止执行</button>';
  else acts = '<button class="btn ghost sm" data-act="noop">再执行一次</button>';

  return '<span class="backlink" data-go="job/runs">← 返回执行记录</span>'
    + '<div class="pagehead" style="margin-bottom:12px"><div class="t1">'
    + '<h1 style="font-size:15px">#'+j.id+' '+j.name+'</h1>'
    + '<p>'+j.tg+' · '+(j.at)+' 开始 · '+(j.du==='—'?'未结束':('耗时 '+j.du))+'</p></div>'
    + '<div class="acts">'+pill(j.st)+acts+'</div></div>'
    + '<div class="grid2">'
    + '<div>'
    + '<div class="card" style="overflow:hidden;margin-bottom:12px">'
    + '<div class="sec"><h2>执行日志</h2><span class="tiny">'+(j.logs.length||0)+' 行</span></div>'
    + '<div class="logbox">'+logs+'</div></div>'
    + '<div class="card"><div class="sec"><h2>参数</h2><span class="tiny mono">idem: job-'+j.id+'</span></div>'
    + '<div style="padding:2px 16px 14px"><table class="ptab" style="table-layout:fixed">'+params+'</table></div></div>'
    + '</div>'
    + '<div>'
    + '<div class="card" style="margin-bottom:12px"><div class="sec"><h2>执行信息</h2></div>'
    + '<dl class="dl" style="grid-template-columns:78px 1fr;padding:12px 16px;font-size:12.5px">'
    + '<dt class="dim">发起人</dt><dd>'+j.by+'</dd>'
    + '<dt class="dim">审批人</dt><dd>'+(j.apr || '—')+'</dd>'
    + '<dt class="dim">目标</dt><dd>'+j.tg+'</dd>'
    + '<dt class="dim">并发锁</dt><dd class="mono" style="font-size:11.5px">'+j.tg+'</dd>'
    + '<dt class="dim">申请原因</dt><dd style="font-size:12px">'+esc(j.reason)+'</dd></dl></div>'
    + '<div class="card"><div class="sec"><h2>状态机</h2></div>'
    + '<div style="padding:12px 16px 16px">'+steps+'</div></div>'
    + '</div></div>';
}

function viewJob(seg){
  var s = subnav('job', seg);
  var acts = (s.page.k === 'runs' || s.page.k === 'library') ? bindBtn('发起作业','job:execute','') : '';
  var top = head('作业', '执行能力只在这里，别的平台调它，不自己写', acts);
  if(!s.page.done) return top + s.html + todoBody(s.page);
  if(s.page.k === 'runs' && seg[2]) return s.html + runBody(seg[2]);

  var body;
  if(s.page.k === 'library'){
    body = '<div class="tplgrid">' + TPLS.map(function(t){
      return '<div class="card tpl"><div style="display:flex;justify-content:space-between;align-items:center">'
        + '<h3>'+t.n+'</h3><span class="risk risk-'+t.r+'">'+t.tag+'</span></div>'
        + '<p>'+t.d+'</p><div class="m"><span>K8s Job</span><span>需审批</span>'
        + '<button class="btn ghost sm'+(can('job:execute')?'':' is-off')+'" data-need="job:execute" title="'+(can('job:execute')?'':'缺少能力 job:execute')+'">发起</button>'
        + '</div></div>';
    }).join('') + '</div>';
  } else {
    body = '<div class="card"><table><thead><tr><th>ID</th><th>作业</th><th>目标</th><th>状态</th><th>发起人</th><th>耗时</th></tr></thead><tbody>'
      + JOBS.map(function(j){
        return '<tr data-run="'+j.id+'" style="cursor:pointer"><td class="mono dim">#'+j.id+'</td><td>'+j.name+'</td><td class="dim">'+j.tg+'</td>'
          + '<td>'+pill(j.st)+'</td><td class="dim">'+j.by+'</td><td class="dim mono">'+j.du+'</td></tr>';
      }).join('') + '</tbody></table></div>';
  }

  return top + s.html + body;
}

function viewRelease(seg){
  var s = subnav('release', seg);
  var acts = s.page.k === 'list' ? bindBtn('新建发布单','release:create','') : '';
  var top = head('效能', '发布单、版本、灰度节奏', acts);
  if(!s.page.done) return top + s.html + todoBody(s.page);

  var rows = RELEASES.map(function(r){
    return '<tr><td class="mono">'+r.v+'</td><td>'+r.app+'</td><td>'+pill(r.st)+'</td>'
      + '<td class="dim">'+r.sl+'</td><td class="dim">'+r.by+'</td><td class="dim">'+r.tm+'</td></tr>';
  }).join('');
  return top + s.html
    + '<div class="card"><table><thead><tr><th>版本</th><th>应用</th><th>状态</th><th>阶段</th><th>负责人</th><th>更新</th></tr></thead><tbody>'+rows+'</tbody></table></div>';
}

function viewAsset(seg){
  var s = subnav('asset', seg);
  var acts = s.page.k === 'list'
    ? (bindBtn('导出','asset:export','ghost') + bindBtn('变更归属','asset:write','ghost')) : '';
  var top = head('资产', '谁拥有、依赖什么、最近什么时候动过', acts);
  if(!s.page.done) return top + s.html + todoBody(s.page);

  var rows = ASSETS.map(function(a){
    return '<tr><td><div class="cell-main">'+a.n+'</div><div class="cell-sub">'+a.k+'</div></td>'
      + '<td class="dim">'+a.env+'</td><td class="dim">'+a.own+'</td><td class="dim">'+a.in+'</td>'
      + '<td class="dim mono" style="font-size:11.5px">'+a.dep+'</td><td class="dim">'+a.ch+'</td></tr>';
  }).join('');
  return top + s.html
    + '<div class="card"><table><thead><tr><th>对象</th><th>环境</th><th>归属</th><th>规模</th><th>依赖</th><th>最近变更</th></tr></thead><tbody>'+rows+'</tbody></table></div>';
}

function render(){
  var seg = route();
  var site = SITES[seg[0]] ? seg[0] : 'home';
  renderNav(site);
  renderBell();
  renderUserPanel();

  var html = '';
  if(!can(DOMAIN_CAP[site])){
    html = viewDenied(site);
  } else if(site === 'home') html = viewHome();
  else if(site === 'alert') html = viewAlert(seg);
  else if(site === 'job') html = viewJob(seg);
  else if(site === 'release') html = viewRelease(seg);
  else if(site === 'asset') html = viewAsset(seg);
  else if(site === 'iam') html = viewIam();
  else if(site === 'approve') html = viewApprovals();

  document.getElementById('site').innerHTML = '<div class="page">'+html+'</div>';

  if(site === 'approve' && seg[1]) openApproval(seg[1]);

  var clean = seg.filter(function(s){ return s && s !== 'home'; }).join('/');
  document.getElementById('sb-who').textContent = me().name + ' · ' + roleName(me());
  document.getElementById('sb-url').textContent = 'https://ops.local' + (clean ? '/' + clean : '/');
  document.getElementById('sb-site').textContent = site === 'home' ? '壳内聚合页'
    : ((site === 'iam' || site === 'approve') ? '壳内模块 · 随壳发版' : (SITES[site].name + '站 · 独立产物'));
  document.getElementById('sb-note').textContent = location.hash ? '深链可达' : '根路径';
}

var IDX_CAP = {'告警':'alert:read','作业':'job:read','效能':'release:read','资产':'asset:read'};

function buildResults(kw){
  var q = kw.trim().toLowerCase();
  if(!q) return '';
  var hits = INDEX.filter(function(it){
    if(!can(IDX_CAP[it.d])) return false;
    return (it.t + ' ' + it.s + ' ' + it.d).toLowerCase().indexOf(q) >= 0;
  });
  if(!hits.length) return '<div class="rempty">没有匹配。试试 serving、pg-ha、1024<br><span style="font-size:11px">检索结果也会按你的能力清单过滤</span></div>';

  var order = ['告警','作业','效能','资产'];
  var out = '';
  order.forEach(function(d){
    var g = hits.filter(function(h){ return h.d === d; }).slice(0, 3);
    if(!g.length) return;
    out += '<div class="rgrp">'+d+'</div>';
    out += g.map(function(h){
      return '<div class="res" data-go="'+h.go+'"><div><div class="rt">'+h.t+'</div><div class="rs">'+h.s+'</div></div>'
        + '<span class="rd">'+d+'</span></div>';
    }).join('');
  });
  return out;
}

function usersBody(){
  var rows = PEOPLE.map(function(p){
    var opts = ROLES.map(function(x){
      return '<option value="'+x.id+'"'+(x.id===p.roleId?' selected':'')+'>'+x.name+'</option>';
    }).join('');
    return '<tr class="'+(p.active?'':'umuted')+'">'
      + '<td><div style="display:flex;align-items:center;gap:8px"><span class="avatar">'+p.avatar+'</span>'
      + '<div><div class="cell-main">'+p.name+(p.id===state.who?' <span class="tiny">当前登录</span>':'')+'</div>'
      + '<div class="cell-sub mono">'+p.account+'</div></div></div></td>'
      + '<td class="dim">'+p.group+'</td>'
      + '<td><select class="sel" data-person-role="'+p.id+'">'+opts+'</select></td>'
      + '<td class="dim mono" style="font-size:11.5px">'+capsOf(p.roleId).length+' 项</td>'
      + '<td><span class="sw'+(p.active?' on':'')+'" data-act="toggle-user" data-id="'+p.id+'" title="'+(p.active?'点击停用':'点击启用')+'"></span></td>'
      + '<td class="dim">'+p.last+'</td></tr>';
  }).join('');

  return '<div class="card"><div class="sec"><h2>用户</h2>'
    + '<button class="btn sm" data-act="new-user">新建用户</button></div>'
    + '<table><thead><tr><th>成员</th><th>组</th><th>角色</th><th>能力</th><th>状态</th><th>最近登录</th></tr></thead><tbody>'+rows+'</tbody></table></div>'
    + '<p class="tiny" style="margin-top:10px">停用只禁止登录，历史操作记录保留；能力只由角色决定，不对个人单独授权。</p>';
}

function pmDraft(role){
  var d = state.pm.draft;
  if(!d || d.roleId !== role.id){
    d = { roleId: role.id, caps: role.caps.slice(0) };
    state.pm.draft = d;
  }
  return d;
}

function pmDiff(role, draft){
  if(!draft) return {add:[], del:[]};
  return {
    add: draft.caps.filter(function(c){ return role.caps.indexOf(c) < 0; }),
    del: role.caps.filter(function(c){ return draft.caps.indexOf(c) < 0; })
  };
}

function pmDirty(){
  var role = ROLES.filter(function(r){ return r.id === state.pm.roleId; })[0];
  if(!role || !state.pm.draft) return false;
  var d = pmDiff(role, state.pm.draft);
  return d.add.length > 0 || d.del.length > 0;
}

function viewPermRoles(){
  var rid = state.pm.roleId;
  var role = ROLES.filter(function(x){ return x.id === rid; })[0] || ROLES[0];
  var draft = pmDraft(role);

  var rail = ROLES.map(function(r){
    var n = PEOPLE.filter(function(p){ return p.roleId === r.id; }).length;
    return '<div class="roleitem'+(r.id===role.id?' on':'')+'" data-role-id="'+r.id+'">'
      + '<div class="rn">'+r.name+'</div>'
      + '<div class="rm">'+n+' 人 · '+r.caps.length+' 项能力</div></div>';
  }).join('');

  var matrix = DOMAINS.map(function(d){
    var chosen = d.caps.filter(function(x){ return draft.caps.indexOf(x.c) >= 0; }).length;
    var rows = d.caps.map(function(x){
      var on = draft.caps.indexOf(x.c) >= 0;
      return '<label class="caprow"><input type="checkbox" data-cap="'+x.c+'"'+(on?' checked':'')+'>'
        + '<div><div class="cn">'+x.c+'</div><div class="cd">'+x.d+'</div></div></label>';
    }).join('');
    return '<div class="dom"><div class="dh">'+d.name+'<span data-dc="'+d.key+'">'+chosen+'/'+d.caps.length+'</span></div>'+rows+'</div>';
  }).join('');

  var members = PEOPLE.filter(function(p){ return p.roleId === role.id; });
  var memText = members.length ? members.map(function(p){ return p.name; }).join('、') : '还没有成员';
  var diff = pmDiff(role, draft);
  var dirty = diff.add.length || diff.del.length;

  return '<div class="pmwrap">'
    + '<div class="rolelist">'+rail
    + '<div class="rladd"><button class="btn ghost sm" style="width:100%" data-act="new-role">新建角色</button></div>'
    + '</div>'
    + '<div>'
    + '<div class="card">'
    + '<div class="rolehead"><div><h2>'+role.name+'</h2><p>'+role.desc+'</p></div>'
    + '<div class="acts"><span class="tiny">成员：'+memText+'</span>'
    + (role.builtin ? '<span class="dtag">内置</span>' : '<span class="dtag">自定义</span>')
    + '</div></div>'
    + '<div class="matrix">'+matrix+'</div>'
    + '</div>'
    + '<div class="savebar'+(dirty?'':' off')+'" id="savebar">'
    + '<div class="si">未保存：'+(diff.add.length ? '<b class="plus">+'+diff.add.length+'</b> ' : '')
    + (diff.del.length ? '<b class="minus">−'+diff.del.length+'</b>' : '')+'</div>'
    + '<div class="sa"><button class="btn ghost sm" data-act="pm-reset">放弃</button>'
    + '<button class="btn sm" data-act="pm-save">保存</button></div>'
    + '</div>'
    + '</div></div>';
}

function viewPermLog(){
  var rows = CHANGES.map(function(c){
    return '<div style="display:flex;gap:14px;padding:11px 16px;border-bottom:1px solid #F1EFEA">'
      + '<span class="mono tiny" style="flex:0 0 86px;color:var(--text-3)">'+c.t+'</span>'
      + '<span style="flex:0 0 62px">'+c.who+'</span>'
      + '<span style="font-size:12.5px">'+c.text+'</span></div>';
  }).join('');
  return '<div class="card">'+rows+'</div>'
    + '<p class="tiny" style="margin-top:10px">权限变更只追加不修改，和作业审计走同一套存储。</p>';
}

function viewPermClients(){
  var rows = CLIENTS.map(function(c){
    return '<tr class="'+(c.status==='active'?'':'umuted')+'">'
      + '<td><div class="cell-main">'+c.name+'</div><div class="cell-sub mono">'+c.clientId+'</div></td>'
      + '<td class="dim" style="font-size:11.5px">'+c.type+'</td>'
      + '<td class="dim mono" style="font-size:11px;word-break:break-all;max-width:220px">'+c.redirect+'</td>'
      + '<td>'+c.scopes.map(function(s){ return '<span class="capchip">'+s+'</span>'; }).join(' ')+'</td>'
      + '<td>'+(c.status==='active' ? '<span class="pill ok">启用</span>' : '<span class="pill idle">已停用</span>')+'</td>'
      + '<td class="dim">'+c.last+'</td></tr>';
  }).join('');

  return '<div class="card" style="padding:14px 16px;margin-bottom:12px">'
    + '<div style="display:flex;align-items:center;gap:8px"><span style="font-size:12.5px;font-weight:500">本系统自己是 OIDC Provider</span>'
    + '<span class="dtag">issuer</span></div>'
    + '<p class="tiny" style="margin-top:4px">四个站、外部系统、CLI 全部走这一套，不再各自接一套登录。</p>'
    + '<div class="mono" style="font-size:11px;line-height:1.95;margin-top:8px;color:var(--text-2)">'
    + 'issuer&nbsp;&nbsp;&nbsp;&nbsp;https://id.ops.local<br>'
    + 'discovery&nbsp;https://id.ops.local/.well-known/openid-configuration<br>'
    + 'jwks&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;https://id.ops.local/.well-known/jwks.json'
    + '</div></div>'
    + '<div class="card"><div class="sec"><h2>OIDC 客户端</h2>'
    + '<button class="btn ghost sm" data-act="new-client">新建客户端</button></div>'
    + '<table><thead><tr><th>应用</th><th>类型</th><th>回调地址</th><th>scopes</th><th>状态</th><th>最近使用</th></tr></thead><tbody>'+rows+'</tbody></table></div>'
    + '<p class="tiny" style="margin-top:10px">scope 里的 <span class="mono">caps</span> 会把能力清单写进 token，站点据此渲染；但校验仍在站点接口，token 只是凭证不是许可。</p>';
}

function viewIam(){
  var tabs = [['users','用户'],['roles','角色与权限'],['clients','应用接入'],['log','变更记录']];
  var tab = state.pm.tab;
  var tabsHtml = '<div class="tabs">' + tabs.map(function(t){
    return '<span class="tab'+(tab===t[0]?' on':'')+'" data-pm-tab="'+t[0]+'">'+t[1]+'</span>';
  }).join('') + '</div>';

  var body = tab === 'roles' ? viewPermRoles()
    : (tab === 'clients' ? viewPermClients()
    : (tab === 'log' ? viewPermLog() : usersBody()));

  return head('用户与权限', '运维系统的身份组件：对内管人与角色，对外用 OIDC 提供同一份身份',
      '<span class="dtag" title="这一模块的成员与角色仍是示例数据，下一步接 authd 的 /api/v1/users">示例数据</span>')
    + tabsHtml + body;
}

function viewDenied(site){
  var need = DOMAIN_CAP[site];
  return '<div class="card deny">'
    + '<div class="dn">这个域对你不可见</div>'
    + '<p>当前身份 <b>'+me().name+' · '+roleName(me())+'</b> 缺少能力 <code>'+need+'</code>。</p>'
    + '<p>左侧导航里也已经没有「'+SITES[site].name+'」这一项 —— 壳在渲染阶段就把它去掉了。</p>'
    + '<div class="hintbox">但请注意：这只挡住了“看一眼”。真实实现里，绕过壳直接请求 <code>'+SITES[site].path+'/api</code> 仍然会到达服务端，拒绝它的是接口自己的校验，不是这里。</div>'
    + '<div style="margin-top:14px"><button class="btn ghost sm" data-go="home">回到概览</button></div>'
    + '</div>';
}

function renderBell(){
  var mine = todosFor(me());
  var badge = document.getElementById('bell-badge');
  if(mine.length){ badge.style.display = ''; badge.textContent = mine.length; }
  else { badge.style.display = 'none'; }

  document.getElementById('bell-list').innerHTML = mine.length ? mine.map(function(t){
    return '<div class="taskrow"><span class="dtag">'+t.d+'</span>'
      + '<div><div class="tt">'+t.t+'</div><div class="ts">'+t.s+'</div></div>'
      + '<button class="btn ghost sm go" data-go="'+t.go+'">处理</button></div>';
  }).join('') : '<div class="taskrow"><div class="ts">没有需要你处理的事。你的能力清单里不含审批类权限。</div></div>';

  var ph = document.querySelector('#panel-bell .ph span');
  if(ph) ph.textContent = mine.length ? ('跨 ' + mine.length + ' 项') : '0 条';
}

function renderUserPanel(){
  var u = me();
  var av = document.querySelector('#btn-user .avatar');
  if(av) av.textContent = u.avatar;

  document.getElementById('who-list').innerHTML =
    '<div class="who-row on" style="cursor:default">'
    + '<span class="avatar">'+u.avatar+'</span>'
    + '<div class="nm">'+u.name+'<span>'+u.email+'</span></div>'
    + '<span class="cur">'+roleName()+'</span>'
    + '</div>'
    + '<div style="padding:2px 14px 12px"><button class="btn ghost sm" style="width:100%" data-act="logout">退出登录</button></div>';

  var all = CAPS.indexOf('*') >= 0;
  document.getElementById('cap-count').textContent = all
    ? ('全部 ' + ALL_CAPS.length + ' 项')
    : (CAPS.length + ' / ' + ALL_CAPS.length);
  document.getElementById('cap-list').innerHTML = ALL_CAPS.map(function(c){
    var has = all || CAPS.indexOf(c) >= 0;
    return '<span class="capchip'+(has?'':' no')+'">'+c+'</span>';
  }).join('');
}

function closePanels(){
  document.getElementById('panel-bell').classList.remove('on');
  document.getElementById('panel-user').classList.remove('on');
  document.getElementById('results').classList.remove('on');
}

function toast(msg){
  var root = document.getElementById('toast-root');
  var el = document.createElement('div');
  el.className = 'toast';
  el.textContent = msg;
  root.appendChild(el);
  void el.offsetWidth;
  el.classList.add('in');
  setTimeout(function(){
    el.classList.remove('in');
    el.classList.add('out');
    setTimeout(function(){ el.remove(); }, 220);
  }, 2200);
}

function closeModal(){
  var root = document.getElementById('modal-root');
  if(root) root.innerHTML = '';
}

function selectRole(id){
  if(pmDirty()){ toast('先保存或放弃当前修改'); return; }
  state.pm.roleId = id;
  state.pm.draft = null;
  render();
}

function onCapToggle(cap, checked){
  var d = state.pm.draft;
  if(!d) return;
  var dom = DOMAINS.filter(function(x){ return x.key === CAP_DOMAIN[cap]; })[0];
  var readCap = dom.caps[0].c;

  if(checked){
    if(d.caps.indexOf(cap) < 0) d.caps.push(cap);
    if(cap !== readCap && d.caps.indexOf(readCap) < 0){
      d.caps.push(readCap);
      var rEl = document.querySelector('[data-cap="'+readCap+'"]');
      if(rEl) rEl.checked = true;
      toast('已自动勾选 ' + readCap + '，否则这项权限没有意义');
    }
  } else {
    d.caps = d.caps.filter(function(c){ return c !== cap; });
    if(cap === readCap){
      var others = dom.caps.map(function(x){ return x.c; }).filter(function(c){
        return c !== readCap && d.caps.indexOf(c) >= 0;
      });
      if(others.length){
        d.caps = d.caps.filter(function(c){ return others.indexOf(c) < 0; });
        others.forEach(function(c){
          var el = document.querySelector('[data-cap="'+c+'"]');
          if(el) el.checked = false;
        });
        toast('已同时关闭该域下的其它动作');
      }
    }
  }
  refreshPm();
}

function refreshPm(){
  var role = ROLES.filter(function(r){ return r.id === state.pm.roleId; })[0];
  var d = state.pm.draft;
  if(!role || !d) return;

  DOMAINS.forEach(function(dom){
    var n = dom.caps.filter(function(x){ return d.caps.indexOf(x.c) >= 0; }).length;
    var el = document.querySelector('[data-dc="'+dom.key+'"]');
    if(el) el.textContent = n + '/' + dom.caps.length;
  });

  var diff = pmDiff(role, d);
  var bar = document.getElementById('savebar');
  if(!bar) return;
  var dirty = diff.add.length || diff.del.length;
  bar.classList.toggle('off', !dirty);
  var si = bar.querySelector('.si');
  if(si){
    si.innerHTML = '未保存：' + (diff.add.length ? '<b class="plus">+'+diff.add.length+'</b> ' : '')
      + (diff.del.length ? '<b class="minus">−'+diff.del.length+'</b>' : '');
  }
}

function pmSave(){
  var role = ROLES.filter(function(r){ return r.id === state.pm.roleId; })[0];
  var d = state.pm.draft;
  if(!role || !d) return;
  var diff = pmDiff(role, d);
  if(!diff.add.length && !diff.del.length){ toast('没有变更'); return; }

  role.caps = d.caps.slice(0);
  var parts = [];
  if(diff.add.length) parts.push('新增 ' + diff.add.join('、'));
  if(diff.del.length) parts.push('移除 ' + diff.del.join('、'));
  var n = PEOPLE.filter(function(p){ return p.roleId === role.id; }).length;
  CHANGES.unshift({t:'刚刚', who:me().name, text:'给角色「'+role.name+'」' + parts.join('，') + '（影响 '+n+' 人）'});

  state.pm.draft = null;
  render();
  toast('已保存，' + n + ' 名成员立即生效');
}

function pmReset(){
  var role = ROLES.filter(function(r){ return r.id === state.pm.roleId; })[0];
  if(!role) return;
  state.pm.draft = { roleId: role.id, caps: role.caps.slice(0) };
  render();
  toast('已放弃修改');
}

function assignRole(pid, roleId){
  var p = PEOPLE.filter(function(x){ return x.id === pid; })[0];
  var r = ROLES.filter(function(x){ return x.id === roleId; })[0];
  if(!p || !r) return;
  p.roleId = roleId;
  CHANGES.unshift({t:'刚刚', who:me().name, text:'把「'+p.name+'」调整为 '+r.name});
  render();
  toast(p.name + ' → ' + r.name + (pid === state.who ? '，你的界面已更新' : ''));
}

function toggleUser(pid){
  var p = PEOPLE.filter(function(x){ return x.id === pid; })[0];
  if(!p) return;
  if(pid === state.who){ toast('不能停用当前登录的自己'); return; }
  p.active = !p.active;
  render();
  toast(p.name + (p.active ? ' 已启用' : ' 已停用，无法登录'));
}

function openNewUser(){
  var opts = ROLES.map(function(r){ return '<option value="'+r.id+'">'+r.name+'</option>'; }).join('');
  document.getElementById('modal-root').innerHTML =
    '<div class="modal-bg" data-act="close-modal"><div class="modal">'
    + '<h3>新建用户</h3><div class="mb">'
    + '<div class="fld"><label>姓名</label><input id="nu-name" placeholder="张三" autocomplete="off"></div>'
    + '<div class="fld"><label>账号</label><input id="nu-acc" placeholder="zhang.san" autocomplete="off"></div>'
    + '<div class="fld"><label>组</label><select id="nu-group"><option value="sre">sre</option><option value="release">release</option><option value="audit">audit</option></select></div>'
    + '<div class="fld"><label>角色</label><select id="nu-role">'+opts+'</select></div>'
    + '<p class="tiny">初始密码通过一次性链接下发，首次登录时由本人设置。</p>'
    + '</div><div class="mf"><button class="btn ghost sm" data-act="close-modal">取消</button>'
    + '<button class="btn sm" data-act="create-user">创建</button></div>'
    + '</div></div>';
}

function createUser(){
  var name = (document.getElementById('nu-name').value || '').trim();
  var acc = (document.getElementById('nu-acc').value || '').trim();
  var group = document.getElementById('nu-group').value;
  var roleId = document.getElementById('nu-role').value;
  if(!name || !acc){ toast('姓名和账号都必填'); return; }
  if(PEOPLE.some(function(p){ return p.account === acc; })){ toast('账号已存在'); return; }

  PEOPLE.push({
    id:'u' + Date.now(), name:name, avatar:name.charAt(0), account:acc,
    group:group, roleId:roleId, active:true, last:'从未登录'
  });
  var rn = ROLES.filter(function(r){ return r.id === roleId; })[0].name;
  CHANGES.unshift({t:'刚刚', who:me().name, text:'新建用户「'+name+'」并分配 '+rn});
  closeModal();
  render();
  toast('已创建 ' + name + '，角色 ' + rn);
}

function openNewRole(){
  var opts = '<option value="none">空白角色</option>' + ROLES.map(function(r){
    return '<option value="'+r.id+'">复制自 '+r.name+'</option>';
  }).join('');
  document.getElementById('modal-root').innerHTML =
    '<div class="modal-bg" data-act="close-modal"><div class="modal">'
    + '<h3>新建角色</h3><div class="mb">'
    + '<div class="fld"><label>角色名</label><input id="nr-name" placeholder="例如：只读值班" autocomplete="off"></div>'
    + '<div class="fld"><label>描述</label><input id="nr-desc" placeholder="这个角色是干什么的" autocomplete="off"></div>'
    + '<div class="fld"><label>初始能力</label><select id="nr-base">'+opts+'</select></div>'
    + '</div><div class="mf"><button class="btn ghost sm" data-act="close-modal">取消</button>'
    + '<button class="btn sm" data-act="create-role">创建</button></div>'
    + '</div></div>';
}

function createRole(){
  var name = (document.getElementById('nr-name').value || '').trim();
  var desc = (document.getElementById('nr-desc').value || '').trim();
  var base = document.getElementById('nr-base').value;
  if(!name){ toast('角色名必填'); return; }
  if(ROLES.some(function(r){ return r.name === name; })){ toast('角色名重复'); return; }

  var id = 'r' + Date.now();
  ROLES.push({
    id:id, name:name, builtin:false,
    desc: desc || '自定义角色',
    caps: base === 'none' ? [] : capsOf(base).slice(0)
  });
  CHANGES.unshift({t:'刚刚', who:me().name, text:'新建角色「'+name+'」'});
  state.pm.roleId = id;
  state.pm.draft = null;
  state.pm.tab = 'roles';
  closeModal();
  render();
  toast('已创建「' + name + '」，现在去勾选能力');
}

function openNewClient(){
  var scopes = ['openid','profile','email','groups','caps'].map(function(s){
    return '<label><input type="checkbox" data-scope="'+s+'"'+(s==='openid'?' checked':'')+'>'+s+'</label>';
  }).join('');
  document.getElementById('modal-root').innerHTML =
    '<div class="modal-bg" data-act="close-modal"><div class="modal">'
    + '<h3>新建 OIDC 客户端</h3><div class="mb">'
    + '<div class="fld"><label>应用名</label><input id="nc-name" placeholder="例如：巡检机器人" autocomplete="off"></div>'
    + '<div class="fld"><label>client_id</label><input id="nc-id" placeholder="patrol-bot" autocomplete="off"></div>'
    + '<div class="fld"><label>类型</label><select id="nc-type"><option value="public + PKCE">public + PKCE（浏览器 / 移动端）</option><option value="confidential">confidential（服务端，有 secret）</option></select></div>'
    + '<div class="fld"><label>回调地址</label><input id="nc-redirect" placeholder="https://your.app/callback" autocomplete="off"></div>'
    + '<div class="fld"><label>scopes</label><div class="scopepick">'+scopes+'</div></div>'
    + '<p class="tiny">只有 <span class="mono">openid</span> 是必须的；<span class="mono">caps</span> 会把能力清单写进 token。</p>'
    + '</div><div class="mf"><button class="btn ghost sm" data-act="close-modal">取消</button>'
    + '<button class="btn sm" data-act="create-client">创建</button></div>'
    + '</div></div>';
}

function createClient(){
  var name = (document.getElementById('nc-name').value || '').trim();
  var cid = (document.getElementById('nc-id').value || '').trim();
  var type = document.getElementById('nc-type').value;
  var redirect = (document.getElementById('nc-redirect').value || '').trim();
  if(!name || !cid || !redirect){ toast('应用名、client_id、回调地址都必填'); return; }
  if(CLIENTS.some(function(c){ return c.clientId === cid; })){ toast('client_id 已存在'); return; }

  var scopes = [];
  document.querySelectorAll('[data-scope]').forEach(function(el){
    if(el.checked) scopes.push(el.getAttribute('data-scope'));
  });

  CLIENTS.push({name:name, clientId:cid, type:type, redirect:redirect, scopes:scopes, status:'active', last:'从未使用'});
  CHANGES.unshift({t:'刚刚', who:me().name, text:'新建 OIDC 客户端「'+name+'」（'+cid+'）'});
  closeModal();
  render();
  toast(type === 'confidential' ? '已创建，secret 只显示一次：sk_' + Math.random().toString(36).slice(2, 14) : '已创建（public 客户端无需 secret）');
}

document.addEventListener('click', function(e){
  var needEl = e.target.closest('[data-need]');
  if(needEl && needEl.classList.contains('is-off')){
    toast('缺少能力 ' + needEl.getAttribute('data-need') + '；接口层同样会拒绝');
    return;
  }

  var tabEl = e.target.closest('[data-pm-tab]');
  if(tabEl){
    state.pm.tab = tabEl.getAttribute('data-pm-tab');
    render();
    return;
  }

  var roleEl = e.target.closest('[data-role-id]');
  if(roleEl){
    selectRole(roleEl.getAttribute('data-role-id'));
    return;
  }

  var runEl = e.target.closest('[data-run]');
  if(runEl){
    go('job/runs/' + runEl.getAttribute('data-run'));
    return;
  }

  var apprEl = e.target.closest('[data-appr]');
  if(apprEl){
    if(e.target.closest('input')) return;
    openApproval(apprEl.getAttribute('data-appr'));
    return;
  }

  var actEl = e.target.closest('[data-act]');
  if(actEl){
    var act = actEl.getAttribute('data-act');
    var aid = actEl.getAttribute('data-id');

    if(act === 'close-modal'){
      if(e.target.closest('.modal')) return;
      closeModal();
    } else if(act === 'pm-save') pmSave();
    else if(act === 'pm-reset') pmReset();
    else if(act === 'toggle-user') toggleUser(aid);
    else if(act === 'new-user') openNewUser();
    else if(act === 'create-user') createUser();
    else if(act === 'new-role') openNewRole();
    else if(act === 'create-role') createRole();
    else if(act === 'new-client') openNewClient();
    else if(act === 'create-client') createClient();
    else if(act === 'appr-approve') decideAppr(aid, true);
    else if(act === 'appr-reject') decideAppr(aid, false);
    else if(act === 'batch-approve') batchApprove();
    else if(act === 'clear-sel'){ state.apprSel = []; render(); }
    else if(act === 'close-drawer') closeDrawer();
    else if(act === 'noop') toast('原型里没有接这一动作');
    else if(act === 'logout') logout();
    return;
  }

  var goEl = e.target.closest('[data-go]');
  if(goEl){
    var p = goEl.getAttribute('data-go');
    closePanels();
    closeDrawer();
    document.getElementById('q').value = '';
    go(p);
    return;
  }

  if(!e.target.closest('.gsearch') && !e.target.closest('.panel') && !e.target.closest('.tools') && !e.target.closest('#sb-who')){
    closePanels();
  }
});

document.addEventListener('change', function(e){
  var pick = e.target.getAttribute && e.target.getAttribute('data-pick');
  if(pick){ togglePick(pick, e.target.checked); return; }
  var cap = e.target.getAttribute && e.target.getAttribute('data-cap');
  if(cap){ onCapToggle(cap, e.target.checked); return; }
  var pid = e.target.getAttribute && e.target.getAttribute('data-person-role');
  if(pid){ assignRole(pid, e.target.value); }
});

async function logout(){
  try{
    await fetch('/api/v1/auth/logout', { method:'POST', credentials:'same-origin' });
  }catch(err){}
  location.href = '/login.html';
}

document.getElementById('btn-bell').addEventListener('click', function(e){
  e.stopPropagation();
  var p = document.getElementById('panel-bell');
  var was = p.classList.contains('on');
  closePanels();
  if(!was) p.classList.add('on');
});

document.getElementById('btn-user').addEventListener('click', function(e){
  e.stopPropagation();
  var p = document.getElementById('panel-user');
  var was = p.classList.contains('on');
  closePanels();
  if(!was) p.classList.add('on');
});

document.getElementById('sb-who').addEventListener('click', function(e){
  e.stopPropagation();
  var p = document.getElementById('panel-user');
  var was = p.classList.contains('on');
  closePanels();
  if(!was) p.classList.add('on');
});

var q = document.getElementById('q');
q.addEventListener('input', function(){
  var html = buildResults(this.value);
  var box = document.getElementById('results');
  box.innerHTML = html;
  box.classList.toggle('on', !!html);
});
q.addEventListener('focus', function(){
  if(this.value.trim()) q.dispatchEvent(new Event('input'));
});

document.addEventListener('keydown', function(e){
  if(e.key === '/' && document.activeElement !== q){
    e.preventDefault();
    q.focus();
  }
  if(e.key === 'Escape'){
    closePanels();
    q.blur();
  }
});

document.getElementById('btn-reload').addEventListener('click', function(){
  try{ sessionStorage.setItem('ops.reloaded', '1'); }catch(err){}
  location.reload();
});

document.getElementById('btn-copy').addEventListener('click', function(){
  var url = document.getElementById('sb-url').textContent;
  if(navigator.clipboard && navigator.clipboard.writeText){
    navigator.clipboard.writeText(url).then(function(){
      toast('已复制 ' + url);
    }, function(){
      toast(url);
    });
  } else {
    toast(url);
  }
});

window.addEventListener('hashchange', function(){ closePanels(); render(); });

// 页面级兜底：脚本一挂，至少能看到原因，而不是一片空白
window.addEventListener('error', function(e){
  var el = document.getElementById('site');
  if(el && !el.innerHTML){
    el.innerHTML = '<div class="page"><div class="card tpanel">'
      + '<div style="font-size:13px;font-weight:500">前端脚本报错</div>'
      + '<p class="tiny" style="margin-top:6px">'+(e.message||'未知错误')+'</p>'
      + '<p class="tiny">'+(e.filename||'')+':'+(e.lineno||'')+'</p></div></div>';
  }
});

async function boot(){
  try{
    var res = await fetch('/api/v1/auth/me', { credentials:'same-origin' });
    if(res.status === 401){
      location.replace('/login.html?next=' + encodeURIComponent(location.pathname + location.hash));
      return;
    }
    if(!res.ok) throw new Error('auth/me ' + res.status);
    applyMe(await res.json());
  }catch(err){
    document.getElementById('site').innerHTML = '<div class="page"><div class="card tpanel">'
      + '<div style="font-size:13px;font-weight:500">连不上认证服务</div>'
      + '<p class="tiny" style="margin-top:6px">'+String(err.message || err)+'</p>'
      + '<p class="tiny" style="margin-top:6px">确认 authd 已启动，且前端代理指向它。</p></div></div>';
    return;
  }
  renderBell();
  render();
}

boot();

try{
  if(sessionStorage.getItem('ops.reloaded')){
    sessionStorage.removeItem('ops.reloaded');
    toast('刷新完成，已按地址栏还原到 ' + (location.hash || '#/home'));
  }
}catch(err){}
