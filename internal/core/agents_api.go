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
	"log"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/haobinfei/ops-hub/internal/core/authz"
)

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
		INSERT INTO core_agents (hostname, ip, os, kernel, arch, cpu_cores, mem_bytes, labels, agent_version)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
		ON CONFLICT (hostname) DO UPDATE SET
			ip=$2, os=$3, kernel=$4, arch=$5, cpu_cores=$6, mem_bytes=$7,
			labels=$8, agent_version=$9, last_seen=now()`,
		host, req.IP, req.OS, req.Kernel, req.Arch, req.CPUCores, req.MemBytes, labels, req.AgentVersion)
	if err != nil {
		log.Printf("agent 注册失败 host=%s: %v", host, err)
		writeErr(w, http.StatusInternalServerError, "保存失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "hostname": host})
}

// listAgents 读所有上报过的机器。
func (s *Server) listAgents(ctx context.Context) ([]Agent, error) {
	rows, err := s.db.Query(ctx, `
		SELECT hostname, ip, os, kernel, arch, cpu_cores, mem_bytes, labels, agent_version,
		       first_seen, last_seen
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
			&a.MemBytes, &raw, &a.AgentVersion, &a.FirstSeen, &a.LastSeen); err != nil {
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
			log.Printf("查询 agent 失败: %v", err)
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		sort.Slice(list, func(i, j int) bool { return list[i].Hostname < list[j].Hostname })
		writeJSON(w, http.StatusOK, map[string]any{"agents": list})
	})(w, r)
}

// handleAgentInstallCommand GET /api/v1/agents/install-command
//
// 给页面「安装 agent」弹窗用：返回一条可直接粘贴执行的命令。
// token 只在有这个能力的人请求时才下发 —— 所以权限比列表严一档（asset:write）。
func (s *Server) handleAgentInstallCommand(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.AssetWrite) {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.AssetWrite)
			return
		}
		token := strings.TrimSpace(os.Getenv("AGENT_TOKEN"))
		// 从请求本身推断平台地址：用户从哪个域名访问，命令里就用哪个。
		//
		// scheme 默认 https，**不要信 X-Forwarded-Proto**：流量是
		// 客户端 → istio gateway → nginx → core，istio 到 nginx 那段是 http，
		// nginx 的 $scheme 于是变成 http 并覆盖了这个头，实际对外是 https
		// （实测就踩了：生成出来的命令里是 http://hub.ss-vip.cn）。
		// 只有 Host 是本机地址时才当成 http（本地开发）。
		scheme := "https"
		if h := r.Host; strings.HasPrefix(h, "localhost") || strings.HasPrefix(h, "127.0.0.1") {
			scheme = "http"
		}
		server := scheme + "://" + r.Host

		cmd := ""
		if token != "" {
			// 显式带 --server：脚本里的默认域名只在标准部署时对，换域名时不至于装错。
			// curl 用 -f：万一 install.sh 404 了，别把一段 HTML 当脚本塞给 bash。
			cmd = fmt.Sprintf(
				"curl -fsSL %s/agent/install.sh | sudo bash -s -- --server %s --token %s",
				server, server, token)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"server":           server,
			"command":          cmd,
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
