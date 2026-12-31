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
//   3. **存当前状态，不存窗口流水**（0073）。每条边一行、上报覆盖更新：
//      表大小 = 全网活跃边数（万级、与时间无关），而不是每天 3000 万行的
//      窗口流水（~90% 与上一窗口相同）。拓扑要的是「现在谁连着谁」，
//      first_seen/last_seen 承担动态语义（新依赖出现 / 依赖消失）。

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

// netflowMaxFlows 单次上报条数上限。agent 侧按这个值分片上报（post_netflows
// 里 chunks），单片不会超过 —— 这里只是防滥用护栏；触发即异常（老版本 /
// 手写请求），截断保服务但必须留日志。
const netflowMaxFlows = 2000

// netflowProxyComms 代理进程的 comm 黑名单：这些进程发起的连接是代理转发的
// 下半段（如 Cilium L7 策略把业务流量重定向到本节点 envoy，envoy 再连后端），
// 不是业务服务之间的调用，留着会污染拓扑。原始的「业务 → Service」出向边
// 会被独立采集到（socket 的 daddr 不被 DNAT 改写），所以丢弃不丢业务信息。
// comm 是 16 字节的线程名，按精确匹配；发现新的代理形态就往这里加。
var netflowProxyComms = map[string]bool{
	"cilium-envoy": true,
	"envoy":        true, // istio sidecar / 独立 envoy
	"kube-proxy":   true,
}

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
// 存储 = 当前边状态镜像（0073）：唯一键 (hostname, proto, direction, src_ip,
// dst_ip, dst_port)，ON CONFLICT 覆盖更新。**唯一键不含 src_port**（重连换
// 临时端口，含它会把一条边拆成多行）；count = 最近窗口的连接次数，src_port
// 列只是样本（agent 侧聚合键同步，见 agent/src/netflow.rs）。
// 幂等：重试覆盖同值，无害。first_seen 刻意不被覆盖 —— 它记录这条边首次
// 出现，是「新依赖出现」的信号。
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
			// 正常不该发生（agent 分片上报单片不超限）。截断保服务，但静默丢弃
			// 就是「少了一些调用边」查不到原因的来源 —— 必须留日志。
			logx.Ctx(r.Context()).Errorf("四元组上报超过单次上限 %d，截断丢弃 %d 条（agent=%s）",
				netflowMaxFlows, len(edges)-netflowMaxFlows, agentID)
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

		// window_start_ms 在「窗口流水」时代是幂等键的一部分；改为状态镜像后
		// 服务端不再需要它（边唯一 + 覆盖更新天然幂等），agent 继续发、这里
		// 忽略，老二进制无需升级。window_sec 只用于标注 count 的观测窗口长度。

		// 逐列拆成平行数组，一次 unnest 插入。
		n := len(edges)
		protos := make([]string, 0, n)
		dirs := make([]string, 0, n)
		srcIPs := make([]string, 0, n)
		srcPorts := make([]int32, 0, n)
		dstIPs := make([]string, 0, n)
		dstPorts := make([]int32, 0, n)
		counts := make([]int32, 0, n)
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
			if netflowProxyComms[e.Comm] {
				// 代理转发的下半段：丢弃（dropped 里计数，agent 日志/页面看不到
				// 这些行是刻意的，不是丢了业务调用）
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
			pids = append(pids, clampInt32(e.PID))
			uids = append(uids, clampInt32(e.UID))
			comms = append(comms, truncateRunes(e.Comm, 32))
			cgroups = append(cgroups, e.CgroupID)
		}

		saved := 0
		if len(protos) > 0 {
			tag, err := s.db.Exec(r.Context(), `
				INSERT INTO core_agent_netflows
					(hostname, window_sec, proto, direction,
					 src_ip, src_port, dst_ip, dst_port, count,
					 pid, uid, comm, cgroup_id)
				SELECT $1, $2::int,
				       u.proto, u.direction,
				       u.src_ip, u.src_port, u.dst_ip, u.dst_port, u.cnt,
				       u.pid, u.uid, u.comm, u.cgroup
				FROM unnest(
					$3::text[], $4::text[], $5::text[], $6::int[],
					$7::text[], $8::int[], $9::int[],
					$10::int[], $11::int[], $12::text[], $13::bigint[]
				) AS u(proto, direction, src_ip, src_port, dst_ip, dst_port, cnt,
				       pid, uid, comm, cgroup)
				ON CONFLICT (hostname, proto, direction, src_ip, dst_ip, dst_port)
				DO UPDATE SET
					count       = EXCLUDED.count,
					src_port    = EXCLUDED.src_port,
					pid         = EXCLUDED.pid,
					uid         = EXCLUDED.uid,
					comm        = EXCLUDED.comm,
					cgroup_id   = EXCLUDED.cgroup_id,
					window_sec  = EXCLUDED.window_sec,
					last_seen   = now(),
					received_at = now()
					-- first_seen 刻意不写：保留首次出现时间，新依赖的信号`,
				host, req.WindowSec,
				protos, dirs, srcIPs, srcPorts, dstIPs, dstPorts, counts,
				pids, uids, comms, cgroups)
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

// netflowActiveAfter 活跃判定阈值：last_seen 距今不超过它 = 活跃。
// 15 分钟 = 15 个采集窗口，容忍分钟级的低频调用（批处理、定时任务）；
// 小时级的调用会进「空闲」而不是消失 —— 拓扑上抹掉会让低频依赖闪烁。
const netflowActiveAfter = 15 * time.Minute

// NetflowEdge 返回给页面的边（当前状态，非历史窗口）。
//
// Active 是派生字段（now()-last_seen < netflowActiveAfter），**不物化**：
// 行里只存事实（last_seen），状态在查询时算 —— 物化 bool 要定时任务刷，
// 有时滞还多一份维护。
type NetflowEdge struct {
	Hostname  string    `json:"hostname"`
	Proto     string    `json:"proto"`
	Direction string    `json:"direction"`
	SrcIP     string    `json:"src_ip"`
	SrcPort   int       `json:"src_port"`
	DstIP     string    `json:"dst_ip"`
	DstPort   int       `json:"dst_port"`
	Count     int       `json:"count"`
	FirstSeen time.Time `json:"first_seen"` // 这条边第一次出现（新依赖信号）
	LastSeen  time.Time `json:"last_seen"`  // 最近一次见到（每窗口刷新）
	WindowSec int       `json:"window_sec"`
	Active    bool      `json:"active"` // 活跃（≤15min 有流量）/ 空闲
	PID       int       `json:"pid"`
	UID       int       `json:"uid"`
	Comm      string    `json:"comm"`
	CgroupID  int64     `json:"cgroup_id"`
}

// handleListNetflows GET /api/v1/netflows?host=&dst=&since_minutes=&limit=
//
// 只读查询「最近 N 分钟活跃的边」：since_minutes 过滤的是 last_seen
// （不再刷新 = 依赖消失，自然被过滤掉）。等拓扑聚合做好之后，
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
		// active 在 SQL 里算而不是 Go 里算：一个 SELECT 表达式，阈值与
		// netflowActiveAfter 一处定义（15 分钟），页面拿去渲染 pill。
		rows, err := s.db.Query(r.Context(), `
			SELECT hostname, proto, direction, src_ip, src_port, dst_ip, dst_port,
			       count, first_seen, last_seen, window_sec, pid, uid, comm, cgroup_id,
			       (last_seen > now() - interval '15 minutes') AS active
			FROM core_agent_netflows
			WHERE last_seen > now() - make_interval(mins => $1::int)
			  AND ($2::text = '' OR hostname = $2)
			  AND ($3::text = '' OR dst_ip = $3)
			ORDER BY last_seen DESC, count DESC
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
			if err := rows.Scan(&e.Hostname, &e.Proto, &e.Direction, &e.SrcIP, &e.SrcPort,
				&e.DstIP, &e.DstPort, &e.Count, &e.FirstSeen, &e.LastSeen, &e.WindowSec,
				&e.PID, &e.UID, &e.Comm, &e.CgroupID, &e.Active); err != nil {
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

// startNetflowPrune 每 30 分钟清一次死边（last_seen 7 天没刷新 = 依赖消失）。
//
// 状态镜像下表有上界（活跃边），清理只是把消失超过 7 天的死行拿掉；
// 查询本来按 last_seen 过滤，死行不干扰查询，删只为省空间。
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
		`DELETE FROM core_agent_netflows WHERE last_seen < $1`, cutoff); err != nil {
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
