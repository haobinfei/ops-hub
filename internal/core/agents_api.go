package core

// 服务器 agent 注册（push 模式）。
//
// 为什么需要它：catalog 靠 k8s 标签，只能覆盖集群内的对象；中间件和将来
// 不在 k8s 里的物理机/VM 根本不会有这些标签。agent 由机器自己主动上报，
// 不依赖平台能不能"看到"它。
//
// 认证用全局 token（header X-Agent-Token），值来自环境变量 AGENT_TOKEN。
// **没配 token 时拒绝一切注册** —— 开放注册等于任何人都能往台账里塞假机器。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// updateEnabled 自更新总开关。默认关 —— 这是能把全部机器一次搞坏的开关，
// 要显式打开（AGENT_AUTOUPDATE=true）才生效。
func updateEnabled() bool {
	return strings.TrimSpace(os.Getenv("AGENT_AUTOUPDATE")) == "true"
}

// agentOfflineAfter 多久没心跳算离线。agent 默认 60s 上报一次，给 3 倍余量。
const agentOfflineAfter = 3 * time.Minute

// Agent 一台上报过的机器。
type Agent struct {
	Hostname     string            `json:"hostname"`
	IP           string            `json:"ip"`
	OS           string            `json:"os"`
	Kernel       string            `json:"kernel"`
	Arch         string            `json:"arch"`
	CPUCores     int               `json:"cpu_cores"`
	MemBytes     int64             `json:"mem_bytes"`
	MemUsed      int64             `json:"mem_used_bytes"`
	Labels       map[string]string `json:"labels"`
	AgentVersion string            `json:"agent_version"`
	FirstSeen    time.Time         `json:"first_seen"`
	LastSeen     time.Time         `json:"last_seen"`
	Online       bool              `json:"online"`
}

type agentRegisterReq struct {
	Hostname     string            `json:"hostname"`
	IP           string            `json:"ip"`
	OS           string            `json:"os"`
	Kernel       string            `json:"kernel"`
	Arch         string            `json:"arch"`
	CPUCores     int               `json:"cpu_cores"`
	MemBytes     int64             `json:"mem_bytes"`
	MemUsed      int64             `json:"mem_used_bytes"`
	Labels       map[string]string `json:"labels"`
	AgentVersion string            `json:"agent_version"`
}

// handleAgentRegister POST /api/v1/agents/register —— agent 注册兼心跳。
//
// 不走 requireIdentity：agent 没有用户会话，用 token 认证。
func (s *Server) handleAgentRegister(w http.ResponseWriter, r *http.Request) {
	want := strings.TrimSpace(os.Getenv("AGENT_TOKEN"))
	if want == "" {
		writeErr(w, http.StatusServiceUnavailable, "服务端未配置 AGENT_TOKEN，拒绝注册")
		return
	}
	if r.Header.Get("X-Agent-Token") != want {
		writeErr(w, http.StatusUnauthorized, "token 不正确")
		return
	}

	var req agentRegisterReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	host := strings.TrimSpace(req.Hostname)
	if host == "" {
		writeErr(w, http.StatusBadRequest, "hostname 必填")
		return
	}

	labels, _ := json.Marshal(req.Labels)
	if len(labels) == 0 || string(labels) == "null" {
		labels = []byte("{}")
	}

	_, err := s.db.Exec(r.Context(), `
		INSERT INTO core_agents (hostname, ip, os, kernel, arch, cpu_cores, mem_bytes, mem_used_bytes, labels, agent_version)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
		ON CONFLICT (hostname) DO UPDATE SET
			ip=$2, os=$3, kernel=$4, arch=$5, cpu_cores=$6, mem_bytes=$7,
			mem_used_bytes=$8, labels=$9, agent_version=$10, last_seen=now()`,
		host, req.IP, req.OS, req.Kernel, req.Arch, req.CPUCores, req.MemBytes, req.MemUsed, labels, req.AgentVersion)
	if err != nil {
		logx.Ctx(r.Context()).Errorf("agent 注册失败 host=%s: %v", host, err)
		writeErr(w, http.StatusInternalServerError, "保存失败")
		return
	}
	upd := agentUpdateInfo(r, req.Arch)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "hostname": host, "update": upd})
}

// agentUpdateInfo 组装自更新下发。没开总开关或没配 sha 时返回 {enabled:false}。
//
// **必须按架构分**：amd64 和 arm64 是两个不同的二进制，sha256 完全不同。
// agent 上报的 arch 是 Rust 的 consts::ARCH（x86_64 / aarch64），产物文件名用的是
// Go 风格（amd64 / arm64），这里做一次映射。
//
// 同时给 `file`：让 agent 用**它自己配置的 server 地址**去拼下载 URL。
// 只给绝对 url 的话，内网机器（安装时用的是内网地址）会被 r.Host 带到公网域名，
// 下载直接失败 —— 而这类失败在日志里只表现为「更新失败，保持当前版本」，很难归因。
func agentUpdateInfo(r *http.Request, rustArch string) map[string]any {
	if !updateEnabled() {
		return map[string]any{"enabled": false}
	}
	arch, sha := "", ""
	switch strings.ToLower(strings.TrimSpace(rustArch)) {
	case "x86_64", "amd64":
		arch, sha = "amd64", strings.TrimSpace(os.Getenv("AGENT_SHA256_AMD64"))
	case "aarch64", "arm64":
		arch, sha = "arm64", strings.TrimSpace(os.Getenv("AGENT_SHA256_ARM64"))
	}
	if arch == "" || sha == "" {
		return map[string]any{"enabled": false}
	}

	scheme := "https"
	if h := r.Host; strings.HasPrefix(h, "localhost") || strings.HasPrefix(h, "127.0.0.1") {
		scheme = "http"
	}
	file := "ops-hub-agent-linux-" + arch
	return map[string]any{
		"enabled": true,
		"sha256":  sha,
		"file":    file,
		"url":     fmt.Sprintf("%s://%s/agent/%s", scheme, r.Host, file),
	}
}

// listAgents 读所有上报过的机器。
func (s *Server) listAgents(ctx context.Context) ([]Agent, error) {
	rows, err := s.db.Query(ctx, `
		SELECT hostname, ip, os, kernel, arch, cpu_cores, mem_bytes, mem_used_bytes, labels,
		       agent_version, first_seen, last_seen
		FROM core_agents ORDER BY hostname`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Agent
	for rows.Next() {
		var a Agent
		var raw []byte
		if err := rows.Scan(&a.Hostname, &a.IP, &a.OS, &a.Kernel, &a.Arch, &a.CPUCores,
			&a.MemBytes, &a.MemUsed, &raw, &a.AgentVersion, &a.FirstSeen, &a.LastSeen); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(raw, &a.Labels)
		a.Online = time.Since(a.LastSeen) < agentOfflineAfter
		out = append(out, a)
	}
	return out, rows.Err()
}

// handleListAgents GET /api/v1/agents
func (s *Server) handleListAgents(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.AssetRead) {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.AssetRead)
			return
		}
		list, err := s.listAgents(r.Context())
		if err != nil {
			logx.Ctx(r.Context()).Error("查询 agent 失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		sort.Slice(list, func(i, j int) bool { return list[i].Hostname < list[j].Hostname })
		writeJSON(w, http.StatusOK, map[string]any{"agents": list})
	})(w, r)
}

// handleAgentInstallCommand GET /api/v1/agents/install-command
//
// 给页面「安装 agent」弹窗用。返回 token 和两个候选地址，命令由前端拼 ——
// 这样用户能就地切换公网/内网，或者自己填一个地址，不用每换一种就多一个接口。
//
// 为什么要内网地址：不是所有服务器都能出网。内网机器访问不了公网域名，
// 但通常能直连内网 VIP / 节点 IP，这时安装和上报都走内网。
func (s *Server) handleAgentInstallCommand(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.AssetWrite) {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.AssetWrite)
			return
		}
		token := strings.TrimSpace(os.Getenv("AGENT_TOKEN"))

		// 对外地址：用户从哪个域名访问就用哪个。
		//
		// scheme 默认 https，**不要信 X-Forwarded-Proto**：流量是
		// 客户端 → istio gateway → nginx → core，istio 到 nginx 那段是 http，
		// nginx 的 $scheme 于是变成 http 并覆盖了这个头，实际对外是 https
		// （实测就踩了：生成出来的命令里是 http://hub.ss-vip.cn）。
		scheme := "https"
		if h := r.Host; strings.HasPrefix(h, "localhost") || strings.HasPrefix(h, "127.0.0.1") {
			scheme = "http"
		}
		external := scheme + "://" + r.Host

		// 内网地址：由部署配置提供（AGENT_INTERNAL_URL），留空表示不提供内网选项。
		internal := strings.TrimRight(strings.TrimSpace(os.Getenv("AGENT_INTERNAL_URL")), "/")

		writeJSON(w, http.StatusOK, map[string]any{
			"token":            token,
			"external":         external,
			"internal":         internal,
			"token_configured": token != "",
		})
	})(w, r)
}

// handleDeleteAgent DELETE /api/v1/agents/{hostname} —— 清掉一条上报记录
func (s *Server) handleDeleteAgent(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.AssetWrite) {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.AssetWrite)
			return
		}
		host := r.PathValue("hostname")
		if _, err := s.db.Exec(r.Context(), `DELETE FROM core_agents WHERE hostname=$1`, host); err != nil {
			writeErr(w, http.StatusInternalServerError, "删除失败")
			return
		}
		_ = s.audit.Record(r.Context(), id.Email, id.ID, "agent.delete", "agent", host, nil)
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})(w, r)
}
