#!/usr/bin/env bash
# ops-hub 服务器 agent 安装脚本
#
# 用法（一条命令装好并注册）：
#   curl -sSL https://hub.ss-vip.cn/agent/install.sh | sudo bash -s -- --token <TOKEN>
#
# 做了什么：
#   1. 按架构下载静态二进制（musl，不依赖系统 glibc/openssl）
#   2. 装到 /usr/local/bin/ops-hub-agent
#   3. 写配置 /etc/ops-hub-agent.env（含 token，权限 600）
#   4. 装两个 systemd 服务并启动：
#        ops-hub-agent   心跳 / 取任务（有网、只读沙箱）
#        ops-hub-runner  本地执行（禁网、可写）
#   5. 立刻登记一次，成功才算装完

set -euo pipefail

SERVER="${OPS_HUB_SERVER:-https://hub.ss-vip.cn}"
TOKEN="${OPS_HUB_TOKEN:-}"
IDC="${OPS_HUB_IDC:-}"
BIN=/usr/local/bin/ops-hub-agent
ENV_FILE=/etc/ops-hub-agent.env
UNIT_AGENT=/etc/systemd/system/ops-hub-agent.service
UNIT_RUNNER=/etc/systemd/system/ops-hub-runner.service
STATE_DIR=/var/lib/ops-hub-agent
LABELS_FILE=/etc/ops-hub-agent.labels

while [ $# -gt 0 ]; do
  case "$1" in
    --token) TOKEN="${2:-}"; shift 2 ;;
    --server) SERVER="${2:-}"; shift 2 ;;
    --labels) LABELS_FILE="${2:-}"; shift 2 ;;
    --idc) IDC="${2:-}"; shift 2 ;;
    -h|--help)
      cat <<'EOF'
用法: install.sh --token <TOKEN> [--server URL] [--idc 机房] [--labels FILE]

  --token   平台生成的 agent 注册 token（必填）
  --server  平台地址，默认 https://hub.ss-vip.cn
  --idc     机房/位置，写进标签随注册上报（装完也能在平台上改）
  --labels  额外的标签文件（每行 key=value），会随注册一起上报

安装后用 systemctl status ops-hub-agent / ops-hub-runner 查看状态。
EOF
      exit 0 ;;
    *) echo "未知参数: $1" >&2; exit 2 ;;
  esac
done

if [ -z "$TOKEN" ]; then
  echo "错误：缺少 --token" >&2
  echo "在平台的「资产 → 服务器」页复制安装命令，里面已经带了 token。" >&2
  exit 2
fi

if [ "$(id -u)" -ne 0 ]; then
  echo "需要 root 权限，请用 sudo 执行" >&2
  exit 2
fi

case "$(uname -m)" in
  x86_64|amd64) ARCH=amd64 ;;
  aarch64|arm64) ARCH=arm64 ;;
  *) echo "不支持的架构: $(uname -m)" >&2; exit 2 ;;
esac

SERVER="${SERVER%/}"
URL="${SERVER}/agent/ops-hub-agent-linux-${ARCH}"

echo "==> 下载 $URL"
TMP="$(mktemp)"
trap 'rm -f "$TMP"' EXIT

download_ok=0
if command -v curl >/dev/null 2>&1; then
  curl -fsSL "$URL" -o "$TMP" && download_ok=1
elif command -v wget >/dev/null 2>&1; then
  wget -qO "$TMP" "$URL" && download_ok=1
else
  echo "需要 curl 或 wget" >&2; exit 2
fi

if [ "$download_ok" -ne 1 ]; then
  echo "" >&2
  echo "❌ 下载失败：$URL" >&2
  echo "   如果这台机器访问不了 $SERVER（比如只能走内网），请在平台的" >&2
  echo "   「资产 → 服务器 → 安装 agent」里切到内网地址，重新复制命令。" >&2
  exit 1
fi

# 校验拿到的是真的 ELF，不是一段 HTML。
# nginx 的 try_files 会把不存在的路径兜底成 index.html 并返回 200，
# 不校验的话会把首页当二进制装上，运行时报 exec format error，很难查。
magic=$(head -c 4 "$TMP" 2>/dev/null | od -An -tx1 2>/dev/null | tr -d ' \n')
if [ "$magic" != "7f454c46" ]; then
  echo "" >&2
  echo "❌ 下载到的不是可执行文件（地址不对，或者该路径没有 agent 二进制）" >&2
  echo "   URL: $URL" >&2
  echo "   确认平台镜像里已经包含 /agent/ 下的构建产物。" >&2
  exit 1
fi

echo "==> 安装到 $BIN"
install -m 0755 "$TMP" "$BIN"

# 配置：token 只给 root 读
umask 077
cat > "$ENV_FILE" <<EOF
OPS_HUB_SERVER=$SERVER
OPS_HUB_TOKEN=$TOKEN
OPS_HUB_INTERVAL=30
# 四元组采集（ADR 0010）：auto = 跟平台的全局开关走（配置页「四元组采集」）；
# 0 = 这台机器强制禁用（eBPF 出问题时的紧急刹车，优先于平台开关）。
# 需要 runner 有 CAP_BPF（上面 unit 里已给）。
OPS_HUB_NETFLOW=${OPS_HUB_NETFLOW:-auto}
EOF
chmod 600 "$ENV_FILE"

if [ ! -f "$LABELS_FILE" ]; then
  cat > "$LABELS_FILE" <<'EOF'
# 这台机器的自定义标签，随注册一起上报（每行 key=value）
# 例：idc=北京-亦庄-A01
#     role=db
EOF
fi

# 机房：安装时带上就不用手工补。写进标签文件，agent 每轮心跳都会带上。
# 替换已有 idc 行（重装时可能换了机房），其他标签保持不动。
if [ -n "$IDC" ]; then
  tmpf="${LABELS_FILE}.tmp"
  grep -v '^idc=' "$LABELS_FILE" 2>/dev/null > "$tmpf" || true
  printf 'idc=%s\n' "$IDC" >> "$tmpf"
  mv "$tmpf" "$LABELS_FILE"
  echo "==> 机房标记：$IDC（写入 $LABELS_FILE）"
fi

# 重装时清掉本地凭据。
#
# enroll 会 rotate secret（同一个 hostname 换发新密钥），所以留着旧 state.json
# 只会让 agent 先拿旧凭据撞一轮 401 再自愈。重装本来就是「重新开始」，直接清掉。
# 只删 state.json（凭据 + 已完成任务记录），保留 update.json（自更新的 blocked 名单）。
if [ -f "$STATE_DIR/state.json" ]; then
  rm -f "$STATE_DIR/state.json"
  echo "==> 已清除旧的 agent 凭据（$STATE_DIR/state.json）"
fi

echo "==> 安装 systemd 服务（两个 unit：agent 与 runner）"

# 为什么是两个 unit：systemd 的沙箱作用于整个 cgroup，agent fork 出来的子进程会
# 继承全部限制（ProtectSystem=strict 下连 /etc 都写不进去）。而 agent 是整机唯一
# 有对外网络面的进程，不能为了「能执行」就把它放开。
#
#   ops-hub-agent   有网 + 只读   → 被攻破最多上报假数据
#   ops-hub-runner  无网 + 可写   → 被攻破也传不出去
#
# 执行在 runner 里，跟两个常驻进程都不在同一个 cgroup，所以**升级 agent 不会
# 杀掉正在跑的作业**。

cat > "$UNIT_AGENT" <<EOF
[Unit]
Description=ops-hub 服务器 agent（心跳 / 取任务）
After=network-online.target
Wants=network-online.target ops-hub-runner.service

[Service]
Type=simple
EnvironmentFile=$ENV_FILE
ExecStart=$BIN --mode agent
Restart=always
RestartSec=10
# 沙箱：根文件系统只读。agent 只写两处 ——
#   /usr/local/bin           自更新时替换自己的二进制
#   /var/lib/ops-hub-agent   凭据、执行记录、与 runner 的 socket
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true
NoNewPrivileges=true
StateDirectory=ops-hub-agent
StateDirectoryMode=0750
ReadWritePaths=/usr/local/bin

[Install]
WantedBy=multi-user.target
EOF

cat > "$UNIT_RUNNER" <<EOF
[Unit]
Description=ops-hub runner（本地执行，禁网）
After=network-online.target

[Service]
Type=simple
EnvironmentFile=$ENV_FILE
ExecStart=$BIN --mode runner
Restart=always
RestartSec=10
# 执行面：必须能写系统，所以不放 ProtectSystem。
# 它没有对外网络 —— 即使被注入，也传不出去、拉不到二阶段 payload。
# 注意 IPAddressDeny 只挡 IP 族，unix socket 不受影响。
NoNewPrivileges=no
PrivateTmp=no
ProtectHome=no
StateDirectory=ops-hub-agent
StateDirectoryMode=0750
IPAddressDeny=any

# 四元组采集（ADR 0010）：在 runner 里加载 eBPF 程序，需要 BPF 与 perf 能力。
# 这是有意的边界让步：采集结果只经本地 unix socket 交给 agent 出网，
# 「有网的不能写、能写的不能连出去」不变；拿掉这两个能力只是让 netflow 采不到，
# 不影响作业执行。
# 5.8+ 内核用 CAP_BPF + CAP_PERFMON；更老的内核只认 CAP_SYS_ADMIN，没有它
# 程序校验就过不去。三个都给，旧内核上多出的那个无害。
# NoNewPrivileges=no 是必需的：AmbientCapabilities 在 NoNewPrivileges=yes 下会被清空。
# 只写 AmbientCapabilities、**不写 CapabilityBoundingSet**：shell 模块要跑
# chown / mount 之类的命令，砍掉 bounding set 会让这些普通 root 操作失败，
# 那就把作业执行一起弄坏了。
AmbientCapabilities=CAP_BPF CAP_PERFMON CAP_SYS_ADMIN

[Install]
WantedBy=multi-user.target
EOF

systemctl daemon-reload
systemctl enable ops-hub-runner >/dev/null 2>&1 || true
systemctl enable ops-hub-agent >/dev/null 2>&1 || true
systemctl restart ops-hub-runner
systemctl restart ops-hub-agent

echo "==> 验证注册"
sleep 3
if systemctl is-active --quiet ops-hub-agent; then
  echo
  echo "✅ 安装完成（hostname: $(cat /proc/sys/kernel/hostname)）"
  echo "   agent：systemctl status ops-hub-agent   （心跳 / 取任务）"
  echo "   runner：systemctl status ops-hub-runner （本地执行）"
  echo "   日志：journalctl -u ops-hub-agent -f"
  echo "   刚才若登记失败，通常是 token 不对或网络不通 —— 日志里会写明原因。"
else
  echo
  echo "❌ agent 没有起来，看日志：" >&2
  journalctl -u ops-hub-agent -n 30 --no-pager >&2 || true
  exit 1
fi
