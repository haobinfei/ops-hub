#!/bin/sh
# cleanup_alert_data.sh —— 一键清理 ops-hub 历史告警/工单数据（ADR 0003 §10）
#
# 做什么（固定顺序，顺序不可反）：
#   ① pg_dump 备份整库（清零不可回滚，只剩这份备份）
#   ② 执行 cleanup_alert_history.sql：先快照行数写 core_audit → TRUNCATE 12 张表 → 核对
#   ③ 可选 --with-drop：执行 drop_fault_class.sql，删除 fault_* 旧表与 fault_class/needs_eval* 列
#   ④ 可选：若设置 REDIS_ADDR 且本机有 redis-cli，执行 cleanup_alert_redis.sh（SCAN + UNLINK）
#   ⑤ 输出核对结果（12 张表行数 + core_audit 清理记录）
#
# 用法：
#   DATABASE_URL='postgres://...' sh deploy/sql/cleanup_alert_data.sh --yes [--with-drop]
#
# 选项：
#   --yes          非交互确认（CI/脚本必须显式给，防止误触）
#   --with-drop    清理后同时 drop 旧表/旧列（必须在新版 core/alertd 已接管前执行；旧版进程会读不到这些表）
#   --skip-redis   skip Redis 清理（即使设置了 REDIS_ADDR）
#   --dump-dir DIR 备份目录，默认 ./backups
#
# 环境变量：
#   DATABASE_URL   必填，PostgreSQL DSN
#   PG_DUMP        pg_dump 路径，默认 pg_dump
#   PSQL           psql 路径，默认 psql
#   REDIS_ADDR     Redis 地址（cleanup_alert_redis.sh 用），默认空 = 跳过

set -eu

SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
REPO_ROOT=$(CDPATH= cd -- "$SCRIPT_DIR/../.." && pwd)

YES=0
WITH_DROP=0
SKIP_REDIS=0
DUMP_DIR="$REPO_ROOT/backups"

while [ $# -gt 0 ]; do
  case "$1" in
    --yes) YES=1 ;;
    --with-drop) WITH_DROP=1 ;;
    --skip-redis) SKIP_REDIS=1 ;;
    --dump-dir)
      shift
      [ $# -gt 0 ] || { echo "错误：--dump-dir 需要一个目录" >&2; exit 2; }
      DUMP_DIR=$1
      ;;
    -h|--help) sed -n '2,30p' "$0"; exit 0 ;;
    *) echo "错误：未知参数 $1" >&2; exit 2 ;;
  esac
  shift
done

if [ -z "${DATABASE_URL:-}" ]; then
  echo "错误：必须设置 DATABASE_URL" >&2
  exit 2
fi

PG_DUMP=${PG_DUMP:-pg_dump}
PSQL=${PSQL:-psql}

command -v "$PG_DUMP" >/dev/null 2>&1 || { echo "错误：找不到 pg_dump（可用 PG_DUMP 指定路径）" >&2; exit 127; }
command -v "$PSQL" >/dev/null 2>&1 || { echo "错误：找不到 psql（可用 PSQL 指定路径）" >&2; exit 127; }

if [ "$YES" -ne 1 ]; then
  if [ ! -t 0 ]; then
    echo "错误：非交互环境必须显式传 --yes" >&2
    exit 2
  fi
  echo "⚠️  即将清理 DATABASE_URL 指向数据库的全部历史告警/工单/实例数据（不可回滚）。"
  echo "    数据库：${DATABASE_URL%%\?*}"
  printf "输入 YES 继续："
  read -r ans
  [ "$ans" = "YES" ] || { echo "已取消"; exit 1; }
fi

mkdir -p "$DUMP_DIR"
TS=$(date +%Y%m%d-%H%M%S)
DUMP_FILE="$DUMP_DIR/opshub-alert-cleanup-$TS.dump"

echo "==> ① pg_dump 备份到 $DUMP_FILE"
"$PG_DUMP" --format=custom --no-owner --no-privileges --file="$DUMP_FILE" "$DATABASE_URL"
if [ ! -s "$DUMP_FILE" ]; then
  echo "错误：备份文件为空，终止清理" >&2
  exit 1
fi
echo "    备份完成：$(du -h "$DUMP_FILE" | awk '{print $1}')"

echo "==> ② 执行 cleanup_alert_history.sql（先快照 → TRUNCATE 12 表 → 核对）"
"$PSQL" "$DATABASE_URL" -v ON_ERROR_STOP=1 -X -q -f "$SCRIPT_DIR/cleanup_alert_history.sql"

if [ "$WITH_DROP" -eq 1 ]; then
  echo "==> ③ 执行 drop_fault_class.sql（drop 旧表与旧列）"
  "$PSQL" "$DATABASE_URL" -v ON_ERROR_STOP=1 -X -q -f "$SCRIPT_DIR/drop_fault_class.sql"
else
  echo "==> ③ 跳过 drop（未传 --with-drop）；如需删除旧表/旧列请加 --with-drop"
fi

if [ "$SKIP_REDIS" -eq 0 ] && [ -n "${REDIS_ADDR:-}" ]; then
  if command -v redis-cli >/dev/null 2>&1; then
    echo "==> ④ 清理 Redis alertengine:for:*（SCAN + UNLINK）"
    REDIS_ADDR="$REDIS_ADDR" sh "$SCRIPT_DIR/cleanup_alert_redis.sh"
  else
    echo "==> ④ 已设置 REDIS_ADDR 但找不到 redis-cli，跳过 Redis 清理" >&2
  fi
else
  echo "==> ④ 跳过 Redis 清理（未设置 REDIS_ADDR 或 --skip-redis）"
fi

echo "==> ⑤ 核对"
"$PSQL" "$DATABASE_URL" -v ON_ERROR_STOP=1 -X -q -At -c "
  SELECT 'core_tickets='||count(*) FROM core_tickets
  UNION ALL SELECT 'core_ticket_alerts='||count(*) FROM core_ticket_alerts
  UNION ALL SELECT 'core_alert_events='||count(*) FROM core_alert_events
  UNION ALL SELECT 'core_incidents='||count(*) FROM core_incidents
  UNION ALL SELECT 'cleanup_audit='||count(*) FROM core_audit WHERE action='alert_history.cleanup'"
echo "✅ 清理完成。备份文件：$DUMP_FILE"
