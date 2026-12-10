-- 0051_incident_links.sql —— 故障实例的父子关联（PRD 05 §#2「未做」项 / US-304）
--
-- 背景：`core_incident_links` 在 0038 就建好了表，但**至今零引用** ——
-- 采集与证据门（`core_app_dependencies` + `Gate`）当年一并落了，父子这一半
-- 一直没接线。后果是一个真实场景没人能解释：
--
--   10 个 app 依赖同一个 DB，DB 打满时 10 个 app 各自报症状。
--   每一条都只和 DB 有"因果边"、没有任何维度交集 → 引擎判 ambiguous（留人工），
--   于是 DB 告警既不建实例、工单也没有 incident_id：运维看到 10 个孤立实例
--   加 1 张无归属的 DB 单，看不出它们是**同一次故障**。
--
-- 本迁移只补约束与注释，不新增列。父子模型（谁记父、谁记子）由
-- `incident` 包的纯函数决定（见 engine.go 的 linkable/linkChildren/linkParents）：
--
--   父 = 共享资源实例（scope=global，merge_key = dep:<kind>:<id>）
--   子 = 各业务症状实例（保留自己的锚点、工单、订阅者）
--   父只记「影响了谁」，且**只一层，禁止成图**（0038 的设计意图）。
--
-- role 目前只有一个合法值 'affected'。写成 CHECK 而不是留着自由文本，
-- 是为了让"只一层 affected"这条设计意图有东西兜住 —— 否则以后有人写
-- 'causes' 就能在这张表上慢慢长出一棵树，而"禁止成图"正是当初定它的理由。

ALTER TABLE core_incident_links DROP CONSTRAINT IF EXISTS core_incident_links_role_check;
ALTER TABLE core_incident_links ADD CONSTRAINT core_incident_links_role_check
    CHECK (role = 'affected');

-- 自己不能是自己的父/子。没有这条约束时，一条判错方向的链路会写进
-- (A, A)，而 `live()` 之后读关系时会把 A 既当父又当子 —— 页面上表现为
-- "A 的共同根因是 A"，没有人会去怀疑是数据错了。
ALTER TABLE core_incident_links DROP CONSTRAINT IF EXISTS core_incident_links_no_self;
ALTER TABLE core_incident_links ADD CONSTRAINT core_incident_links_no_self
    CHECK (parent_id <> child_id);

-- **刻意不加「子只能有一个父」的唯一索引**：DB 打满与 Redis 超时同时发生时，
-- 同一个业务实例确实被两个共享资源影响，两条关系都是事实。
-- 加唯一约束就得二选一，而被丢掉的那条**看不出来**（页面上只显示一个父，
-- 没人会去怀疑少了一个）—— 那是静默丢信息，不是简化。
-- 主键 (parent_id, child_id) 只保证"同一条关系不重复"，读侧返回父列表。
--
-- 反过来也要挡住：如果一个子被多条关系指向**同一个父**，那是 upsert 没写对。
-- 主键已经管住这件事，不需要额外索引。

COMMENT ON TABLE core_incident_links IS
    '故障实例父子关联（PRD 05 §#2）。父 = 共享资源根因实例，子 = 业务症状实例；'
    '只一层，禁止成图；子实例保留自己的锚点与订阅者，父不抢走通知';
COMMENT ON COLUMN core_incident_links.role IS
    '目前只有 affected。写 CHECK 是为了让「只一层」这条设计意图有约束兜住';
COMMENT ON COLUMN core_incident_links.evidence IS
    '为什么判成父子：dep / rule / 命中依据。合并错了要能复盘（US-105 同款要求）';

-- 实例过期回收（ExpireStale）是**单表 UPDATE**，不级联删 links。
-- 父被回收、子还开着时链接会留着指向一个 resolved 的父 —— 这是可以的
-- （读接口按 status 过滤，页面显示"父已恢复"），但必须能按父批量查，
-- 所以 0038 建的主键（parent_id 打头）之外，child 侧也有索引
-- （0038 的 core_incident_links_child），这里只补注释说明这个取舍。
COMMENT ON INDEX core_incident_links_child IS
    '子 → 父 反查（读接口按实例查"我的共同根因是哪个"）。父被 ExpireStale 回收时不级联删除，读侧按 status 过滤';
