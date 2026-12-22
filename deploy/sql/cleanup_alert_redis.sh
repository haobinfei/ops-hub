#!/bin/sh
# cleanup_alert_redis.sh —— 清 alertd 的规则评估状态（ADR 0003 §10）
#
# 规则重建（YAML → 库、按版本发布）后，旧的 alertengine:for:<rule_id>:<fp>
# 状态键全部失去意义（规则 id / 指纹都可能变了）。它们带 TTL 会自然过期，
# 但为免「老 for 状态让新规则误判已持续满足」，在切版窗口里主动清掉。
#
# 用法：
#   REDIS_ADDR=redis-master.redis.svc:6379 sh deploy/sql/cleanup_alert_redis.sh
#
# 注意：禁止 KEYS（会阻塞），只用 --scan。

set -eu
ADDR="${REDIS_ADDR:-127.0.0.1:6379}"
PREFIX="${ALERT_STATE_PREFIX:-alertengine:for:}"

n=0
redis-cli -h "${ADDR%%:*}" -p "${ADDR##*:}" --scan --pattern "${PREFIX}*" |
while IFS= read -r key; do
    redis-cli -h "${ADDR%%:*}" -p "${ADDR##*:}" UNLINK "$key" >/dev/null
    n=$((n + 1))
done

echo "cleaned ${PREFIX}* (with UNLINK, non-blocking)"
