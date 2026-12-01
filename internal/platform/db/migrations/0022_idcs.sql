-- 机房字典。
--
-- 原来是自由文本：登记服务器时手写「北京-亦庄-A01」，写错一个字就是两个机房
-- （和当初负责人手输同一个问题）。改成可维护的字典，登记时选。
--
-- 保留 text 主键而不是自增 id：机房名本身就是业务标识，命令行 --idc 传的也是它。
CREATE TABLE IF NOT EXISTS core_idcs (
    name       text PRIMARY KEY,
    location   text NOT NULL DEFAULT '',   -- 地址 / 城市
    note       text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);

-- 把台账里已经填过的机房自动收进来，避免升级后已有数据在字典里查不到。
INSERT INTO core_idcs (name)
SELECT DISTINCT btrim(idc) FROM core_servers WHERE btrim(idc) <> ''
ON CONFLICT (name) DO NOTHING;
