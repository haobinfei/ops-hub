package core

// 节点四元组（netflow）上报与查询（ADR 0010）。
//
// 需求：知道节点上的服务 / 节点内 Pod 的服务调用了哪些服务，再用四元组的 IP 与
// metrics 里的服务映射（Pod IP、Service ClusterIP）关联，最后汇总成服务动态拓扑。
// 本文件只做「落表 + 最小只读查询」，UI 与 RCA 接入后续做。
//
// 两个接口：
//   POST /api/v1/agent/netflows —— agent 上报一个窗口的去重边（每机 HMAC 验签）
//   GET  /api/v1/netflows       —— 页面/排障只读查询（资产读权限）
//
// 三个设计取舍（与迁移 0070 注释呼应）：
//   1. **窗口起点由 agent 带上来**。服务端不盖 now()，因为幂等键必须跨「同一次上报
//      的重试」稳定 —— 盖服务端的现在，重试就会变成新窗口、把同一条边插两遍。
//      代价是节点时钟可能不准，所以 window_end 由服务端算（start + window_sec），
//      并且查询只按时间窗过滤，不把节点时钟当成绝对真值。
//   2. **一次 unnest 批量插入**。一台上限 2000 条边、几十台机器同时报，逐条 Exec
//      会把连接池打满；和 oncall_roster 的做法一致。
//   3. **不做聚合表**。第一版请求直接把窗口内去重边落下来；拓扑折叠到
//      (src身份 → dst身份) 是平台侧翻译阶段的事（节点只知道自己看到的 IP）。

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// netflowMaxFlows 单次上报条数上限。与 agent 侧 MAX_FLOWS 同值：agent 也会截断，
// 这里只是最后一道防线（老 agent / 手写请求）。
const netflowMaxFlows = 2000

// netflowReqWire 上报体。字段与 agent/src/netflow.rs 的 flow_to_json 对应。
type netflowReqWire struct {
	WindowSec     int64 `json:"window_sec"`
	WindowStartMs int64 `json:"window_start_ms"`
	// Flows 先收成 RawMessage 再解成 []netflowEdge：单条坏数据不该让整批 400，
	// 逐条校验时的错误也更具体。
	Flows json.RawMessage `json:"flows"`
}

// netflowEdge 一条上报的边。
//
// 注意 JSON 里 count/端口等是数字；用 int64 兼容前端与旧格式，
// 端口落库前 clamp 到 0..65535（不信任被管机器的数据）。
type netflowEdge struct {
	Proto       string `json:"proto"`
	Direction   string `json:"direction"`
	SrcIP       string `json:"src_ip"`
	SrcPort     int    `json:"src_port"`
	DstIP       string `json:"dst_ip"`
	DstPort     int    `json:"dst_port"`
	Count       int    `json:"count"`
	FirstSeenMs int64  `json:"first_seen_ms"`
	LastSeenMs  int64  `json:"last_seen_ms"`
	PID         int    `json:"pid"`
	UID         int    `json:"uid"`
	Comm        string `json:"comm"`
	CgroupID    int64  `json:"cgroup_id"`
}

// handleAgentNetflows POST /api/v1/agent/netflows
//
// 幂等：唯一键 (hostname, window_start, proto, direction, src_ip, dst_ip,
// dst_port) + ON CONFLICT DO NOTHING。agent 重试/重复投递不会翻倍。
// **唯一键不含 src_port**：重连换临时端口会把同一条边拆成多行（除端口全同），
// 边身份只有 (proto, direction, src_ip, dst_ip, dst_port)，count = 窗口内连接
// 次数；src_port 列只是首见样本（agent 侧聚合键同步，见 agent/src/netflow.rs）。
func (s *Server) handleAgentNetflows(w http.ResponseWriter, r *http.Request) {
	s.requireAgent(func(w http.ResponseWriter, r *http.Request, agentID string, body []byte) {
		var req netflowReqWire
		if err := json.Unmarshal(body, &req); err != nil {
			writeErr(w, http.StatusBadRequest, "请求格式错误")
			return
		}
		if req.WindowSec <= 0 || req.WindowSec > 3600 {
			req.WindowSec = 60
		}
		var edges []netflowEdge
		if err := json.Unmarshal(req.Flows, &edges); err != nil {
			writeErr(w, http.StatusBadRequest, "flows 格式错误")
			return
		}
		if len(edges) == 0 {
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "saved": 0})
			return
		}
		if len(edges) > netflowMaxFlows {
			edges = edges[:netflowMaxFlows]
		}

		// hostname 从 core_agents 反查：agent_id 是凭据里的，hostname 是台账主键。
		// 查不到说明 agent 已删除/未登记 —— 与心跳一致返回 409，让 agent 走重新登记。
		var host string
		err := s.db.QueryRow(r.Context(),
			`SELECT hostname FROM core_agents WHERE agent_id = $1`, agentID).Scan(&host)
		if errors.Is(err, pgx.ErrNoRows) {
			// 与心跳一致：agent_id 在库里不存在 → 本地凭据是旧的，让 agent 重新登记。
			writeErr(w, http.StatusConflict, "agent_id 与库不一致，请重新登记")
			return
		}
		if err != nil {
			logx.Ctx(r.Context()).Errorf("查 agent 主机名失败 id=%s: %v", agentID, err)
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}

		// 窗口起点：agent 带上来；缺失/异常时退化为「服务端现在 - 窗口长度」，
		// 这样老 agent 也能上报（只是幂等键变成按服务端时间分桶，重试可能多插）。
		nowMs := time.Now().UnixMilli()
		startMs := req.WindowStartMs
		if startMs <= 0 || startMs > nowMs+int64(agentClockSkew/time.Millisecond) {
			startMs = nowMs - req.WindowSec*1000
		}
		// 取整到秒：同一秒内重试 → 同一个 window_start，幂等键才稳定。
		startMs = startMs - startMs%1000
		windowStart := time.UnixMilli(startMs)
		windowEnd := windowStart.Add(time.Duration(req.WindowSec) * time.Second)

		// 逐列拆成平行数组，一次 unnest 插入。
		n := len(edges)
		protos := make([]string, 0, n)
		dirs := make([]string, 0, n)
		srcIPs := make([]string, 0, n)
		srcPorts := make([]int32, 0, n)
		dstIPs := make([]string, 0, n)
		dstPorts := make([]int32, 0, n)
		counts := make([]int32, 0, n)
		firsts := make([]int64, 0, n)
		lasts := make([]int64, 0, n)
		pids := make([]int32, 0, n)
		uids := make([]int32, 0, n)
		comms := make([]string, 0, n)
		cgroups := make([]int64, 0, n)

		dropped := 0
		for _, e := range edges {
			e.Proto = strings.ToLower(strings.TrimSpace(e.Proto))
			if e.Proto != "tcp" && e.Proto != "udp" {
				dropped++
				continue
			}
			e.Direction = normalizeDirection(e.Direction)
			if e.Direction == "" {
				dropped++
				continue
			}
			if strings.TrimSpace(e.SrcIP) == "" || strings.TrimSpace(e.DstIP) == "" {
				dropped++
				continue
			}
			if e.SrcPort < 0 || e.SrcPort > 65535 || e.DstPort < 0 || e.DstPort > 65535 {
				dropped++
				continue
			}
			if e.Count <= 0 {
				e.Count = 1
			}
			if e.Count > math.MaxInt32 {
				e.Count = math.MaxInt32
			}
			protos = append(protos, e.Proto)
			dirs = append(dirs, e.Direction)
			srcIPs = append(srcIPs, e.SrcIP)
			srcPorts = append(srcPorts, int32(e.SrcPort))
			dstIPs = append(dstIPs, e.DstIP)
			dstPorts = append(dstPorts, int32(e.DstPort))
			counts = append(counts, int32(e.Count))
			firsts = append(firsts, clampMs(e.FirstSeenMs))
			lasts = append(lasts, clampMs(e.LastSeenMs))
			pids = append(pids, clampInt32(e.PID))
			uids = append(uids, clampInt32(e.UID))
			comms = append(comms, truncateRunes(e.Comm, 32))
			cgroups = append(cgroups, e.CgroupID)
		}

		saved := 0
		if len(protos) > 0 {
			tag, err := s.db.Exec(r.Context(), `
				INSERT INTO core_agent_netflows
					(hostname, window_start, window_end, proto, direction,
					 src_ip, src_port, dst_ip, dst_port, count,
					 first_seen_ms, last_seen_ms, pid, uid, comm, cgroup_id)
				SELECT $1, $2::timestamptz, $3::timestamptz,
				       u.proto, u.direction,
				       u.src_ip, u.src_port, u.dst_ip, u.dst_port, u.cnt,
				       u.first_ms, u.last_ms, u.pid, u.uid, u.comm, u.cgroup
				FROM unnest(
					$4::text[], $5::text[], $6::text[], $7::int[],
					$8::text[], $9::int[], $10::int[],
					$11::bigint[], $12::bigint[],
					$13::int[], $14::int[], $15::text[], $16::bigint[]
				) AS u(proto, direction, src_ip, src_port, dst_ip, dst_port, cnt,
				       first_ms, last_ms, pid, uid, comm, cgroup)
				ON CONFLICT (hostname, window_start, proto, direction, src_ip, dst_ip, dst_port)
				DO NOTHING`,
				host, windowStart, windowEnd,
				protos, dirs, srcIPs, srcPorts, dstIPs, dstPorts, counts,
				firsts, lasts, pids, uids, comms, cgroups)
			if err != nil {
				logx.Ctx(r.Context()).Errorf("写四元组失败 host=%s len=%d: %v", host, len(protos), err)
				writeErr(w, http.StatusInternalServerError, "保存失败")
				return
			}
			saved = int(tag.RowsAffected())
		}

		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"saved":   saved,
			"dropped": dropped,
		})
	})(w, r)
}

func normalizeDirection(d string) string {
	switch strings.ToLower(strings.TrimSpace(d)) {
	case "out", "egress", "client":
		return "out"
	case "in", "ingress", "server":
		return "in"
	default:
		return ""
	}
}

func clampMs(v int64) int64 {
	if v < 0 {
		return 0
	}
	return v
}

func clampInt32(v int) int32 {
	if v < 0 {
		return 0
	}
	if v > math.MaxInt32 {
		return math.MaxInt32
	}
	return int32(v)
}

// truncateRunes 按 rune 截断，避免把 UTF-8 截成半个字符（comm 来自任意进程名）。
func truncateRunes(s string, max int) string {
	if len(s) <= max {
		return s
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

// ---------- 只读查询 ----------

// NetflowEdge 返回给页面的边。
type NetflowEdge struct {
	Hostname    string    `json:"hostname"`
	WindowStart time.Time `json:"window_start"`
	WindowEnd   time.Time `json:"window_end"`
	Proto       string    `json:"proto"`
	Direction   string    `json:"direction"`
	SrcIP       string    `json:"src_ip"`
	SrcPort     int       `json:"src_port"`
	DstIP       string    `json:"dst_ip"`
	DstPort     int       `json:"dst_port"`
	Count       int       `json:"count"`
	FirstSeenMs int64     `json:"first_seen_ms"`
	LastSeenMs  int64     `json:"last_seen_ms"`
	PID         int       `json:"pid"`
	UID         int       `json:"uid"`
	Comm        string    `json:"comm"`
	CgroupID    int64     `json:"cgroup_id"`
}

// handleListNetflows GET /api/v1/netflows?host=&dst=&since_minutes=&limit=
//
// 最小只读查询：点开一台机器能看到它在窗口里连了谁。等拓扑聚合做好之后，
// 这里退化成排障下钻用的明细接口。
func (s *Server) handleListNetflows(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.AssetRead) {
			writeErr(w, http.StatusForbidden, "缺少能力 "+authz.AssetRead)
			return
		}
		host := strings.TrimSpace(r.URL.Query().Get("host"))
		dst := strings.TrimSpace(r.URL.Query().Get("dst"))
		minutes := 15
		if v := r.URL.Query().Get("since_minutes"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 7*24*60 {
				minutes = n
			}
		}
		limit := 200
		if v := r.URL.Query().Get("limit"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 2000 {
				limit = n
			}
		}

		// 过滤条件走位置参数、不拼字符串：host 与 dst 都是用户输入。
		rows, err := s.db.Query(r.Context(), `
			SELECT hostname, window_start, window_end, proto, direction,
			       src_ip, src_port, dst_ip, dst_port, count,
			       first_seen_ms, last_seen_ms, pid, uid, comm, cgroup_id
			FROM core_agent_netflows
			WHERE window_end > now() - make_interval(mins => $1::int)
			  AND ($2::text = '' OR hostname = $2)
			  AND ($3::text = '' OR dst_ip = $3)
			ORDER BY window_start DESC, count DESC
			LIMIT $4`, minutes, host, dst, limit)
		if err != nil {
			logx.Ctx(r.Context()).Error("查询四元组失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		defer rows.Close()

		out := make([]NetflowEdge, 0, 64)
		for rows.Next() {
			var e NetflowEdge
			if err := rows.Scan(&e.Hostname, &e.WindowStart, &e.WindowEnd, &e.Proto, &e.Direction,
				&e.SrcIP, &e.SrcPort, &e.DstIP, &e.DstPort, &e.Count,
				&e.FirstSeenMs, &e.LastSeenMs, &e.PID, &e.UID, &e.Comm, &e.CgroupID); err != nil {
				logx.Ctx(r.Context()).Error("扫描四元组失败", "err", err)
				writeErr(w, http.StatusInternalServerError, "查询失败")
				return
			}
			out = append(out, e)
		}
		if err := rows.Err(); err != nil {
			logx.Ctx(r.Context()).Error("遍历四元组失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"edges": out, "count": len(out)})
	})(w, r)
}

// netflowRetention 保留 7 天，与迁移 0070 的注释一致。
const netflowRetention = 7 * 24 * time.Hour

// startNetflowPrune 每 30 分钟清一次过期窗口。
//
// 不做迁移里的删除：迁移会被重放，删数据不该是「重放幂等」的一部分。
// 过期判断用 window_end 而不是 received_at：时钟偏差时前者来自服务端自己算的
// start+window_sec，更可信。
func (s *Server) startNetflowPrune(ctx context.Context) {
	go func() {
		t := time.NewTicker(30 * time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.pruneNetflows(ctx)
			}
		}
	}()
}

// pruneNetflows 清理一轮，失败只记日志（下个 tick 再试）。
func (s *Server) pruneNetflows(ctx context.Context) {
	cutoff := time.Now().Add(-netflowRetention)
	if _, err := s.db.Exec(ctx,
		`DELETE FROM core_agent_netflows WHERE window_end < $1`, cutoff); err != nil {
		logx.Ctx(ctx).Error("清理过期四元组失败", "err", err)
	}
}

// ---------- 全局开关（core_netflow_config，单行表） ----------
//
// 两层开关（ADR 0010 决定四）：
//   平台开关（这里）    = 「要不要采」的意图，页面/API 改，心跳下发到 agent；
//   本机刹车（agent env OPS_HUB_NETFLOW=0）= 某台机器 eBPF 出问题时的紧急禁用，
//   优先于平台开关 —— 平台开了、本机刹着，就是不采。
// 默认关：打开之前先确认 agent 已升级（心跳才会认 netflow 下发）且 runner 有 CAP_BPF。

// NetflowConfig 单行配置的页面视图。
type NetflowConfig struct {
	Enabled   bool       `json:"enabled"`
	UpdatedBy string     `json:"updated_by,omitempty"`
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
}

// netflowEnabled 读全局开关。表不存在（迁移未跑完）回退 false —— fail-closed：
// 配置缺失时宁可少采，也不能在没准备好权限的机器上反复报错。
func (s *Server) netflowEnabled(ctx context.Context) bool {
	var on bool
	if err := s.db.QueryRow(ctx,
		`SELECT enabled FROM core_netflow_config WHERE id = 1`).Scan(&on); err != nil {
		return false
	}
	return on
}

// handleGetNetflowConfig GET /api/v1/config/netflow（登录可读，页面要展示）
func (s *Server) handleGetNetflowConfig(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		cfg, err := s.netflowConfigRow(r.Context())
		if err != nil {
			logx.Ctx(r.Context()).Error("查询四元组采集配置失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"config": cfg,
			// 生效路径写死在后端：页面抄一份的话，改了下发机制这里就不会跟着变
			"effective_note": "保存后随下一次心跳下发（≤30 秒），agent 在下一个采集窗口生效（≤60 秒）。" +
				"机器上的 OPS_HUB_NETFLOW=0 是本机紧急刹车，优先于这里的开关。",
		})
	})(w, r)
}

// netflowConfigRow 读整行；行不存在（迁移未跑完）回退默认关。
func (s *Server) netflowConfigRow(ctx context.Context) (NetflowConfig, error) {
	cfg := NetflowConfig{Enabled: false}
	err := s.db.QueryRow(ctx, `
		SELECT enabled, updated_by, updated_at
		FROM core_netflow_config WHERE id = 1`).
		Scan(&cfg.Enabled, &cfg.UpdatedBy, &cfg.UpdatedAt)
	if err != nil {
		return NetflowConfig{Enabled: false}, nil
	}
	return cfg, nil
}

// handleSaveNetflowConfig PUT /api/v1/config/netflow（iam:manage，与排查手册同档）
func (s *Server) handleSaveNetflowConfig(w http.ResponseWriter, r *http.Request) {
	s.requireManage(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		var in NetflowConfig
		if err := readJSON(r, &in); err != nil {
			writeErr(w, http.StatusBadRequest, "请求格式错误")
			return
		}
		before, _ := s.netflowConfigRow(r.Context())
		if _, err := s.db.Exec(r.Context(), `
			UPDATE core_netflow_config
			SET enabled = $1, updated_by = $2, updated_at = now()
			WHERE id = 1`, in.Enabled, id.Email); err != nil {
			logx.Ctx(r.Context()).Error("保存四元组采集配置失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "保存失败")
			return
		}
		_ = s.audit.Record(r.Context(), id.Email, id.ID, "config.netflow.update", "config", "netflow",
			map[string]any{"before": map[string]any{"enabled": before.Enabled},
				"after": map[string]any{"enabled": in.Enabled}})
		cfg, err := s.netflowConfigRow(r.Context())
		if err != nil {
			cfg = in
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "config": cfg})
	})(w, r)
}
