-- ops-hub auth 初始结构。
-- 单租户：authd 只服务运维中枢自己，没有 tenant_id。
-- platform_role 只回答「能不能进认证控制台」，业务权限由中枢的 authz 判定。

CREATE EXTENSION IF NOT EXISTS citext;
CREATE EXTENSION IF NOT EXISTS pgcrypto;

CREATE TABLE IF NOT EXISTS users (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    email         citext UNIQUE NOT NULL,
    name          text NOT NULL DEFAULT '',
    password_hash text NOT NULL,
    platform_role text NOT NULL DEFAULT 'user' CHECK (platform_role IN ('admin', 'user')),
    status        text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'disabled')),
    last_login_at timestamptz,
    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS groups (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    name        citext UNIQUE NOT NULL,
    description text NOT NULL DEFAULT '',
    created_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS group_members (
    user_id  uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    group_id uuid NOT NULL REFERENCES groups(id) ON DELETE CASCADE,
    PRIMARY KEY (user_id, group_id)
);

-- OIDC 客户端。secret_hash 为空表示 public client（必须 PKCE）。
CREATE TABLE IF NOT EXISTS oauth_clients (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    client_id     text UNIQUE NOT NULL,
    name          text NOT NULL DEFAULT '',
    secret_hash   text,
    redirect_uris text[] NOT NULL DEFAULT '{}',
    scopes        text[] NOT NULL DEFAULT '{openid,profile,email}',
    created_at    timestamptz NOT NULL DEFAULT now()
);

-- 浏览器会话：存哈希，不存原始 token。
CREATE TABLE IF NOT EXISTS sessions (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    token_hash bytea UNIQUE NOT NULL,
    user_id    uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    ip         text NOT NULL DEFAULT '',
    user_agent text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz NOT NULL,
    revoked_at timestamptz
);
CREATE INDEX IF NOT EXISTS idx_sessions_user ON sessions (user_id);

-- 授权码：一次性，5 分钟，存哈希。
CREATE TABLE IF NOT EXISTS auth_codes (
    code_hash             bytea PRIMARY KEY,
    client_id             text NOT NULL,
    user_id               uuid NOT NULL,
    redirect_uri          text NOT NULL,
    scope                 text NOT NULL,
    nonce                 text NOT NULL DEFAULT '',
    code_challenge        text NOT NULL DEFAULT '',
    code_challenge_method text NOT NULL DEFAULT '',
    expires_at            timestamptz NOT NULL,
    used_at               timestamptz,
    created_at            timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS refresh_tokens (
    token_hash bytea PRIMARY KEY,
    client_id  text NOT NULL,
    user_id    uuid NOT NULL,
    scope      text NOT NULL,
    expires_at timestamptz NOT NULL,
    revoked_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_refresh_user ON refresh_tokens (user_id);

-- 只记登录事件（登录/登出/失败），业务审计在中枢 core。
CREATE TABLE IF NOT EXISTS login_events (
    id         bigserial PRIMARY KEY,
    email      citext,
    user_id    uuid,
    result     text NOT NULL,
    ip         text NOT NULL DEFAULT '',
    user_agent text NOT NULL DEFAULT '',
    at         timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_login_events_at ON login_events (at DESC);
