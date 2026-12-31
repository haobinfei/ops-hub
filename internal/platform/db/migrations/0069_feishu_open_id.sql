-- 0069_feishu_open_id.sql —— 飞书扫码登录（ADR 0009）
--
-- users.feishu_open_id 把飞书身份（open_id）挂到平台账号上：
--   - 首次飞书登录按邮箱匹配绑定；无匹配且 FEISHU_JIT 开启时自动建号；
--   - 部分唯一索引兜底「一个飞书账号最多绑一个平台用户」，NULL 不受约束；
--   - 密码登录完全不受影响：不绑定的用户照常用密码。

ALTER TABLE users ADD COLUMN IF NOT EXISTS feishu_open_id text;

CREATE UNIQUE INDEX IF NOT EXISTS idx_users_feishu_open_id
    ON users (feishu_open_id) WHERE feishu_open_id IS NOT NULL;
