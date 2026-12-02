-- 一批「不需要审批」的只读巡检作业。
--
-- 判据只有一条：**它不改任何东西**。只读才能免审批 —— 只要写盘、重启服务、
-- 删数据，就必须走 approve.mode = single/dual，不管看起来多安全。
-- 「这个操作很轻」不是免审批的理由，「这个操作没有副作用」才是。
--
-- 顺带修一个体验问题：原来发起表单里 dry-run 默认勾上，对读操作来说第一次跑
-- 只会打印一遍脚本本身。加 dry_run_default，让模板自己声明要不要默认试运行。

ALTER TABLE core_job_templates
    ADD COLUMN IF NOT EXISTS dry_run_default bool NOT NULL DEFAULT true;

-- disk.df 是只读的，不需要默认试运行
UPDATE core_job_templates SET dry_run_default = false WHERE name = 'disk.df';
UPDATE core_job_templates SET dry_run_default = false WHERE name = 'echo';

INSERT INTO core_job_templates
    (name, title, executor, spec, params, risk, idempotent, approve, dry_run_default, description, created_by)
VALUES
 ('mem.top', '内存与 swap（free -m）', 'shell',
  '{"script":"free -m; echo; swapon --show 2>/dev/null || echo （没有启用 swap）"}',
  '[]', 'low', true, '{"mode":"none"}', false,
  '只读：看内存、缓存与 swap 占用。缓存高不一定是问题，MemAvailable 才是准的。', 'seed'),

 ('load.uptime', '负载与核数（uptime / nproc）', 'shell',
  '{"script":"uptime; echo; echo \"CPU 核数: $(nproc)\""}',
  '[]', 'low', true, '{"mode":"none"}', false,
  '只读：1 分钟 / 5 分钟 / 15 分钟负载，以及这台机器有几个核（判断负载高不高必须看核数）。', 'seed'),

 ('proc.top', 'CPU 占用前 10 进程', 'shell',
  '{"script":"ps -eo pid,pcpu,pmem,etime,comm --sort=-pcpu | head -11"}',
  '[]', 'low', true, '{"mode":"none"}', false,
  '只读：按 CPU 排序的前 10 个进程。排查「机器卡但不知道谁在跑」时第一个看这个。', 'seed'),

 ('net.listen', '监听端口（ss -lnt）', 'shell',
  '{"script":"if command -v ss >/dev/null 2>&1; then ss -lnt | head -40; else netstat -lnt 2>/dev/null | head -40; fi"}',
  '[]', 'low', true, '{"mode":"none"}', false,
  '只读：本机在监听哪些 TCP 端口，以及在哪个地址上监听（0.0.0.0 和 127.0.0.1 差别很大）。', 'seed'),

 ('svc.status', '服务状态（systemctl）', 'shell',
  '{"script":"a=$(systemctl is-active \"$OPSHUB_UNIT\" 2>&1 || true); e=$(systemctl is-enabled \"$OPSHUB_UNIT\" 2>&1 || true); echo \"unit=$OPSHUB_UNIT\"; echo \"active=$a\"; echo \"enabled=$e\""}',
  '[{"k":"unit","label":"服务名","type":"string","required":true,"default":"","help":"systemd 单元名，例如 nginx / sshd / postgresql"}]',
  'low', true, '{"mode":"none"}', false,
  '只读：查一个 systemd 服务是不是活着、是不是开机自启。服务没起来是结论，不是作业失败，所以退出码始终 0。', 'seed'),

 ('log.tail', '最近日志（journalctl）', 'shell',
  '{"script":"journalctl -u \"$OPSHUB_UNIT\" -n \"${OPSHUB_LINES:-50}\" --no-pager 2>&1 || true"}',
  '[{"k":"unit","label":"服务名","type":"string","required":true,"default":"","help":"systemd 单元名"},{"k":"lines","label":"行数","type":"string","required":false,"default":"50","help":"取最近多少行，默认 50"}]',
  'low', true, '{"mode":"none"}', false,
  '只读：拉某个服务的最近日志。需要这台机器上 agent 有读 journal 的权限。', 'seed'),

 ('net.ping', '连通性（ping）', 'shell',
  '{"script":"if ping -c 3 -W 2 \"$OPSHUB_HOST\"; then echo \"结论：可达\"; else echo \"结论：不可达\"; fi"}',
  '[{"k":"host","label":"目标地址","type":"string","required":true,"default":"","help":"IP 或域名，从这台机器发起的连通性测试"}]',
  'low', true, '{"mode":"none"}', false,
  '只读：从目标机器往外 ping。用来区分「平台连不上」和「这台机器自己也出不去」。', 'seed'),

 ('time.sync', '时间同步（timedatectl）', 'shell',
  '{"script":"timedatectl status 2>&1 | head -12 || date -R"}',
  '[]', 'low', true, '{"mode":"none"}', false,
  '只读：时区、NTP 是否同步、当前时间。agent 签名依赖时间，时间漂了会直接表现为「签名不正确」。', 'seed')
ON CONFLICT (name) DO NOTHING;
