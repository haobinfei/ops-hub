-- 0068_release.sql —— 发布域（PRD docs/prd/07-Kargo发布集成-PRD.md v0.13）
--
-- 六张表：release_apps（发布应用）/ release_app_credentials（仓库凭据密文）/
-- release_orders（发布单）/ release_executions（执行记录）/ release_events（事件）/
-- release_versions（版本发现器结果）。
--
-- 关键决定：
--   - v0.11 起一次发布 = 一次 commit（同时写 next 与 main 两侧 key）+ 两次 Argo CD sync；
--     所以 release_orders 只有一个 commit_sha + rollback_commit（不再有 next_commit / main_commit）。
--   - 业务两侧 Application 关闭 syncPolicy.automated（ADR 0007）；平台持 ARGOCD_SYNC_TOKEN 调 sync。
--   - gitops 凭据明文用主密钥（RELEASE_SECRET_KEY，env 注入、不进库）AES-256-GCM 加密后
--     进 release_app_credentials（ADR 0006）；release_apps.repo.auth 只存 mode/username/source。
--   - 同一应用同一时刻只允许一张单在跑（部分唯一索引，并发锁）。

CREATE TABLE IF NOT EXISTS release_apps (
  id            text PRIMARY KEY,              -- 应用 id（全局唯一，小写字母/数字/中划线）
  name          text NOT NULL,
  owner         text,                          -- 归属团队（接 core_team_ns；空 = 仅全局权限可见）
  version_mode  text NOT NULL,                 -- locked | independent
  repo          jsonb NOT NULL,                -- {url, branch, file, auth:{mode, username, source, envRef?}}（不含明文）
  components    jsonb NOT NULL,                -- [{id, versionSource:{type, chart, constraint}}]
  sides         jsonb NOT NULL,                -- locked: {next:{key,argoApp}, main:{...}}；independent: componentSides[]
  checks        jsonb NOT NULL DEFAULT '{}',   -- 最近一次落地检查 {id, comps, argo, keys, owner: ok|warn|bad}
  enabled       boolean NOT NULL DEFAULT true,
  created_by    text NOT NULL,
  created_at    timestamptz NOT NULL DEFAULT now(),
  updated_at    timestamptz NOT NULL DEFAULT now()
);

-- 仓库凭据本体：加密后在平台库（ADR 0006），独立表、只写不读；主密钥走 env，不进库。
CREATE TABLE IF NOT EXISTS release_app_credentials (
  app_id       text PRIMARY KEY REFERENCES release_apps(id) ON DELETE CASCADE,
  mode         text NOT NULL,                  -- token | basic | ssh
  cipher       bytea NOT NULL,                 -- AES-256-GCM 密文（AAD = app_id）
  nonce        bytea NOT NULL,                 -- 12 字节随机
  key_version  integer NOT NULL DEFAULT 1,
  updated_by   text NOT NULL,
  updated_at   timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS release_orders (
  id              text PRIMARY KEY,            -- 短 id（展示用，如 R-1042）
  app_id          text NOT NULL,               -- 发布应用 id
  version_mode    text NOT NULL,               -- locked | independent
  components      jsonb NOT NULL DEFAULT '[]', -- [{component, version, digest, state, commit}]；单组件＝长度 1
  version_label   text NOT NULL,               -- 冗余展示：0.8.0 / 整组锁版
  state           text NOT NULL,               -- draft / pending_approval / approved / promoting_next / observing / promoting_main / succeeded / failed / rolled_back / cancelled
  current_leg     text,                        -- next | main
  commit_sha      text,                        -- 本单唯一 commit（v0.11：一次写 next+main 两侧 key）
  rollback_commit text,                        -- 回滚 commit（恢复本单写过的 key）
  observing_until timestamptz,
  verdict         text,                        -- PASS / FAIL / INCONCLUSIVE
  created_by      text NOT NULL,
  approved_by     text,
  created_at      timestamptz NOT NULL DEFAULT now(),
  updated_at      timestamptz NOT NULL DEFAULT now(),
  UNIQUE (app_id, id)
);

-- 并发锁：同一应用同一时刻只允许一张在跑（部分唯一索引）。
CREATE UNIQUE INDEX IF NOT EXISTS release_orders_one_running
  ON release_orders (app_id)
  WHERE state IN ('promoting_next', 'observing', 'promoting_main', 'rolling_back');

CREATE INDEX IF NOT EXISTS release_orders_app_idx ON release_orders (app_id, created_at DESC);

CREATE TABLE IF NOT EXISTS release_executions (
  id            bigserial PRIMARY KEY,
  order_id      text NOT NULL REFERENCES release_orders(id),
  component     text,                          -- 组件 id（locked 整组为空；independent 必填）
  action        text NOT NULL,                 -- next（commit + sync 小流量侧）| main（仅 sync 主侧，无新 commit）| rollback
  commit_before text,                          -- 写前 branch HEAD
  commit_sha    text,                          -- action=main 行照抄本单 commit（不产生新 commit）
  argo_app      text NOT NULL,                 -- test-serving-next / test-serving
  argo_revision text,                          -- Argo CD status.sync.revision（收敛后记）
  argo_health   text,                          -- Healthy / Progressing / Degraded
  status        text NOT NULL,                 -- running | succeeded | failed
  message       text,                          -- 失败原因（push 被拒 / 收敛超时 / 403 …）
  started_at    timestamptz NOT NULL DEFAULT now(),
  finished_at   timestamptz
);

CREATE INDEX IF NOT EXISTS release_executions_order_idx ON release_executions (order_id, started_at);

CREATE TABLE IF NOT EXISTS release_events (
  id          bigserial PRIMARY KEY,
  order_id    text NOT NULL REFERENCES release_orders(id),
  component   text,                            -- 组件 id（单组件为空；independent 必填）
  action      text NOT NULL,                   -- create / submit / approve / reject / start / release / rollback / retry / judge / cancel ...
  actor       text NOT NULL,                   -- ops-hub 登录邮箱
  comment     text,
  commit_sha  text,                            -- 该事件关联的 git commit
  detail      jsonb,
  at          timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS release_events_order_idx ON release_events (order_id, at);

CREATE TABLE IF NOT EXISTS release_versions (
  app_id        text NOT NULL,
  component     text NOT NULL,
  version       text NOT NULL,
  digest        text,
  source        text,                          -- helm | image | git
  source_ref    text,                          -- chart 名 / 镜像 repo:tag / git tag
  discovered_at timestamptz NOT NULL,          -- 源上的发布时间（能拿到就填）
  first_seen_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (app_id, component, version)
);
