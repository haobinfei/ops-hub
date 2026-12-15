-- 0059_rca_remediation_exec.sql —— 自愈提案的**执行生命周期**
--
-- 0058 只解决了「提案存得下」（remediation JSONB）。这个迁移解决「提案执行到哪一步」。
--
-- 为什么不能靠 remediation 字段自己推：提案是**不变的快照**（神农当时怎么说就怎么写），
-- 而执行是一串带先后关系的事实（谁批的、批了哪几步、派了哪几条作业、司命验收说了什么）。
-- 把它们混进同一个 JSONB，等于让「当初的建议」和「后来的处置」互相覆盖 —— 复盘时
-- 想问「神农原本建议回滚，人只批了第一步」就没有任何地方能回答。
--
-- 状态机（每个状态都对应一个必须能回答的业务问题）：
--
--   ''           没有生命周期。= 没提案（remediation IS NULL），或提案刚写入但还没落状态。
--   proposed     已出方，等人工审批。           → 「有没有待我批的自愈？」
--   approved     人已批准，作业正在建。         → 短暂中间态（建作业失败会转 failed）
--   executing    作业已入队/在跑，等终态。      → 「现在在做什么？」
--   verifying    作业跑完，等司命复查指标。      → 「做完了，好没好还不知道」
--   succeeded    验收通过（司命 close_ticket）。 → 「可以收口了」
--   rolled_back  验收不过，按回滚指引处理。      → 「改坏了，要回退」
--   escalated    验收不过且判断需要升级。        → 「压不住了，喊人来」
--   failed       执行环节失败（建作业失败/作业失败/超时/验收服务不可用）
--   rejected     人工拒绝，不再执行。
--
-- 为什么状态集写进 CHECK 而不是只在 Go 里管：这是一个会**真的改线上系统**的状态机，
-- 状态漂移（比如写了个 'ok'）会让 sweep 永远扫不到、工单卡在「执行中」。
-- 代价是将来加状态要一次迁移 —— 这个代价是故意的，加状态本来就该同时改 sweep 逻辑
-- 与前端渲染，逼着一起上。
--
-- 回滚同样是改系统的动作，所以 rolled_back 只是「标记需要回滚 + 记下回滚指引」，
-- 真的回滚要再走一次审批（见 internal/rca/remediation.go 的注释）。

ALTER TABLE rca_finding
    -- 生命周期状态。空 = 无提案 / 老数据（0058 之前的行一律为 ''）。
    ADD COLUMN IF NOT EXISTS remediation_status text NOT NULL DEFAULT '',
    -- 人**实际批准**的动作子集。必须独立于 remediation.actions 存：
    -- 神农给了 3 步、人只批了第 1 步时，司命的 VerifyRequest.executed_actions
    -- 要拿的是「真的下发了什么」，拿提案原文就是把没执行的动作当作已执行。
    ADD COLUMN IF NOT EXISTS remediation_approved_actions jsonb,
    ADD COLUMN IF NOT EXISTS remediation_approved_by      text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS remediation_approved_at      timestamptz,
    -- 这次自愈派出去的核心作业 run id（数组）。让「提案 → 具体哪几条作业」
    -- 可点开追溯，也让 sweep 靠它查作业是否已到终态。
    ADD COLUMN IF NOT EXISTS remediation_job_ids         jsonb NOT NULL DEFAULT '[]'::jsonb,
    -- 司命的验收回执（recovered / decision / summary / evidence）。
    ADD COLUMN IF NOT EXISTS remediation_verify          jsonb,
    -- 失败原因。失败也要能看见 —— 静默停在 executing 是最难查的形态。
    ADD COLUMN IF NOT EXISTS remediation_error           text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS remediation_finished_at     timestamptz,
    -- 当初拼给模型的事实包。司命验收时要拿它回答「原来坏的是什么」——
    -- 现拼一份是不行的：那时告警多半已经恢复，重拼出来的事实包会显示
    -- 「一切正常」，而司命正是要判断「对这么个故障做的修复有没有把它弄好」。
    -- 空串 = 老数据（迁移前那次调查没留）。
    ADD COLUMN IF NOT EXISTS original_ask                text NOT NULL DEFAULT '',
    -- 「该终态是否已经通知过人」的幂等标记，由 cored 的通知 sweep 写。
    --
    -- 为什么需要它：终态一旦落库，cored 的 sweep 每轮都会看到它。
    -- 没有这个标记就只有两种结局——每轮重复通知（值班被打扰到关掉通知），
    -- 或者只通知一次且靠内存记（cored 一重启就再发一遍，或者干脆漏发）。
    -- 谁通知过、什么时候通知的，必须是库里的事实。
    ADD COLUMN IF NOT EXISTS remediation_notified_at      timestamptz;

COMMENT ON COLUMN rca_finding.remediation_status IS
    '自愈生命周期：proposed|approved|executing|verifying|succeeded|rolled_back|escalated|failed|rejected。'
    '空 = 无提案或老数据。状态集在 CHECK 约束里，加状态要一次迁移（故意如此）。';
COMMENT ON COLUMN rca_finding.remediation_approved_actions IS
    '人工实际批准并下发的动作子集。NULL = 未审批。必须与 remediation.actions（神农原始提案）分开存。';
COMMENT ON COLUMN rca_finding.remediation_job_ids IS
    '自愈派出的核心作业 run id 数组，供追溯与 sweep 判终态。';
COMMENT ON COLUMN rca_finding.remediation_verify IS
    '司命（/v1/verify）的验收回执 JSON：recovered / decision / summary / evidence。';
COMMENT ON COLUMN rca_finding.remediation_finished_at IS
    '自愈生命周期走到终态的时刻（含 failed/rolled_back/escalated 与 rejected）。';
COMMENT ON COLUMN rca_finding.original_ask IS
    '当初拼给模型的事实包。司命（/v1/verify）拿它作"原故障背景"——不能现拼，'
    '那时告警多半已恢复，重拼会显示"一切正常"。';
COMMENT ON COLUMN rca_finding.remediation_notified_at IS
    '自愈终态的通知幂等标记（由 cored 的 sweep 写）。NULL = 还没通知过。'
    '不能在内存里记：cored 重启会重复发或漏发。';

-- CHECK 约束要幂等：迁移只跑一次，但开发环境可能手工重放过这个文件。
DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint WHERE conname = 'rca_remediation_status_chk'
    ) THEN
        ALTER TABLE rca_finding
            ADD CONSTRAINT rca_remediation_status_chk CHECK (remediation_status IN (
                '', 'proposed', 'approved', 'executing', 'verifying',
                'succeeded', 'rolled_back', 'escalated', 'failed', 'rejected'));
    END IF;
END $$;

-- sweep 每 5 秒扫一次「非终态」的行。绝大多数行是空串（无提案），
-- 所以用部分索引把扫描面压到实际上正在自愈的少数几行。
-- 终态（succeeded/rolled_back/escalated/failed/rejected）不进索引：
-- 它们只被页面按单读，不会进扫描。
CREATE INDEX IF NOT EXISTS rca_remediation_active_idx ON rca_finding (remediation_status)
    WHERE remediation_status IN ('approved', 'executing', 'verifying');

CREATE INDEX IF NOT EXISTS rca_remediation_proposed_idx ON rca_finding (ticket_id)
    WHERE remediation_status = 'proposed';

-- ---------------------------------------------------------------------------
-- 内置自愈模板
--
-- 「谁能执行」由服务端白名单（internal/rca/remediation.go 的 actionRegistry）决定，
-- 「执行什么」由这里的模板决定 —— 两处必须都改才算接通一个动作。
-- 脚本由服务端持有，**不接受模型提供的命令文本**：神农只给 action/target/params，
-- 参数经服务端校验后以环境变量（OPSHUB_<大写参数名>）注入，不做字符串拼接。
--
-- 注意 dry_run_default=false：自愈动作默认就是真干。留 true 的话第一次点下去
-- 只会打印一遍脚本、什么都不做，而审批卡片上写着「已执行」—— 最难发现的那种错。
-- ---------------------------------------------------------------------------

INSERT INTO core_job_templates
    (name, title, executor, spec, params, risk, idempotent, approve, dry_run_default, description, created_by)
VALUES
 ('rca.clean-disk-logs', 'RCA 自愈：清理磁盘日志', 'shell',
  '{"script":"#!/bin/sh\nset -eu\np=\"${OPSHUB_PATH:?未指定清理目录}\"\nd=\"${OPSHUB_KEEP_DAYS:-7}\"\necho \"== 清理前 ==\"\ndf -hT \"$p\" 2>/dev/null || true\necho \"命中：$p 下修改时间早于 $d 天的 *.log* 文件（最多 64MiB 单个）\"\nn=$(find \"$p\" -xdev -type f -name '\''*.log*'\'' -mtime +\"$d\" -size -64M -print 2>/dev/null | wc -l)\necho \"待删除 $n 个\"\nfind \"$p\" -xdev -type f -name '\''*.log*'\'' -mtime +\"$d\" -size -64M -delete 2>/dev/null || true\necho \"== 清理后 ==\"\ndf -hT \"$p\" 2>/dev/null || true"}',
  '[{"k":"path","label":"清理目录","type":"string","required":true,"default":"/var/log","help":"只清理该目录下、超过保留天数未修改的 *.log* 文件"},
    {"k":"keep_days","label":"保留天数","type":"string","required":false,"default":"7","help":"修改时间早于 N 天的日志才删。调小会删得更狠"}]',
  'mid', true, '{"mode":"none"}', false,
  '自愈动作 host_clean_disk_logs 的执行体。只删普通文件、只删 *.log*、只删超过保留天数的，'
  '单个超过 64MiB 的跳过（可能是刚轮转、还在写的大文件）。', 'seed'),

 ('rca.restart-service', 'RCA 自愈：重启系统服务', 'shell',
  '{"script":"#!/bin/sh\nset -eu\ns=\"${OPSHUB_SERVICE:?未指定要重启的服务}\"\necho \"== 重启前 ==\"\nsystemctl is-active \"$s\" 2>&1 || true\nsystemctl restart \"$s\"\nsleep 2\necho \"== 重启后 ==\"\nsystemctl is-active \"$s\" 2>&1 || true\nsystemctl status \"$s\" --no-pager -n 10 2>&1 || true"}',
  '[{"k":"service","label":"服务名","type":"string","required":true,"default":"","help":"systemd 单元名，如 nginx.service。服务名写错会在 restart 时报错"}]',
  'high', true, '{"mode":"none"}', false,
  '自愈动作 restart_unhealthy_pod 在**主机语境**下的执行体：平台没有 k8s 通道，'
  '资产模型是主机（见 assets_infra.go），所以「重启不健康的实例」落成「重启该主机上的 systemd 服务」。'
  '服务名由神农给出但经服务端校验（非空 + 字符集受限），不接受任意命令。', 'seed')
ON CONFLICT (name) DO NOTHING;
