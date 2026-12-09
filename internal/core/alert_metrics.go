package core

// 降噪度量（PRD 02 · M0 / E7 · US-701）。
//
// 先能衡量，再动逻辑：没有这组数字，M1 合并引擎改完也没法判断到底变好还是变坏。
// 口径尽量贴着已有表，不新增物化表：
//
//	告警总数  core_alert_events 里窗口内 status=firing 的行数
//	建单数    core_tickets 窗口内新建、且不是证据孤儿单（source<>'alert_evidence'）
//	被抑制    触发事件当时落在某条静默窗口内（规则 glob + 团队 + 标签，与 ticket.Silence 同口径）
//	被合并    merged_into 非空、且窗口内发生合并的单（目前只有证据孤儿单这条路径）
//
// 「误抑制率 / 合并准确率」（US-702）需要人工标记「并错了 / 不该抑制」，现在没有这个入口，
// 所以响应里显式列出 notes，不做估算 —— 度量最怕口径含糊。
//
// 静默匹配必须是「事件发生时刻落在窗口内」，不能用当前静默状态反推：
// 否则一条昨天才建的静默会把上周的告警也算成「被抑制」。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// RuleMetric 是按规则下钻的一行。
type RuleMetric struct {
	RuleName string `json:"rule_name"`
	Events   int    `json:"events"`
	Silenced int    `json:"silenced"`
	Tickets  int    `json:"tickets"`
}

// ClassMetric 是按故障类别下钻的一行（建单口径）。
type ClassMetric struct {
	FaultClass string `json:"fault_class"`
	Tickets    int    `json:"tickets"`
}

// AlertMetrics 是一次度量查询的结果。字段名即前端读的名字。
type AlertMetrics struct {
	WindowDays  int    `json:"window_days"`
	Since       string `json:"since"`
	GeneratedAt string `json:"generated_at"`

	Funnel struct {
		AlertEvents int `json:"alert_events"`
		Tickets     int `json:"tickets"`
		Silenced    int `json:"silenced"`
		Merged      int `json:"merged"`
	} `json:"funnel"`

	ByRule  []RuleMetric  `json:"by_rule"`
	ByClass []ClassMetric `json:"by_class"`

	Health struct {
		OrphansOpen       int     `json:"orphans_open"`
		OrphanOldestHours float64 `json:"orphan_oldest_hours"`
		MissingAppRate    float64 `json:"missing_app_rate"`
		// MissingDimRate 是「维度取不到」的比例（US-205）：合并要有 cluster/node/
		// service 才能定位，取不到时引擎会静默回退（退到 namespace 或干脆不合并），
		// 而这件事目前没有任何可见性 —— 静默失效最危险（原则 4）。
		// 口径：窗口内触发事件里，cluster 标签为空的占比。cluster 是硬边界，
		// 它缺失是最该被看见的一种。
		MissingDimRate float64 `json:"missing_dim_rate"`
		// LowConfidence 是按 namespace 弱兜底合并的实例数（PRD 05 待办 #7）：
		// 这类合并最容易被误判成"同 namespace 就是同故障"。
		LowConfidence int `json:"low_confidence"`
		// AnchorUpCount 是窗口内锚点被上移的次数（US-703）。升级太频繁 = 分诊不准。
		AnchorUpCount int `json:"anchor_up_count"`
	} `json:"health"`

	Notes []string `json:"notes"`

	missingApp int // 窗口内没打 app_id 的触发事件数，只用来算 MissingAppRate
	missingDim int // 窗口内没打 cluster 的触发事件数，只用来算 MissingDimRate
}

type alertMetricsCache struct {
	mu   sync.Mutex
	at   time.Time
	days int
	data *AlertMetrics
}

const alertMetricsTTL = 2 * time.Minute

// handleAlertMetrics GET /api/v1/alerts/metrics?days=7
func (s *Server) handleAlertMetrics(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.AlertRead) {
			writeErr(w, http.StatusForbidden, "需要 alert:read")
			return
		}
		days := 7
		if v := r.URL.Query().Get("days"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 90 {
				days = n
			}
		}
		m, err := s.alertMetrics(r.Context(), days)
		if err != nil {
			logx.Ctx(r.Context()).Error("降噪度量查询失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "度量查询失败")
			return
		}
		writeJSON(w, http.StatusOK, m)
	})(w, r)
}

func (s *Server) alertMetrics(ctx context.Context, days int) (*AlertMetrics, error) {
	s.aMetrics.mu.Lock()
	if s.aMetrics.data != nil && s.aMetrics.days == days && time.Since(s.aMetrics.at) < alertMetricsTTL {
		d := s.aMetrics.data
		s.aMetrics.mu.Unlock()
		return d, nil
	}
	s.aMetrics.mu.Unlock()

	m, err := s.computeAlertMetrics(ctx, days)
	if err != nil {
		return nil, err
	}
	s.aMetrics.mu.Lock()
	s.aMetrics.data = m
	s.aMetrics.days = days
	s.aMetrics.at = time.Now()
	s.aMetrics.mu.Unlock()
	return m, nil
}

func (s *Server) computeAlertMetrics(ctx context.Context, days int) (*AlertMetrics, error) {
	since := time.Now().AddDate(0, 0, -days)
	m := &AlertMetrics{
		WindowDays:  days,
		Since:       since.Format(time.RFC3339),
		GeneratedAt: time.Now().Format("2006-01-02 15:04:05"),
		ByRule:      []RuleMetric{},
		ByClass:     []ClassMetric{},
	}

	// 1) 静默 → 正则映射：Postgres 没有 glob，规则模式在 Go 里转成正则后按行查 jsonb。
	//    这也保证与 path.Match（建单侧判定）语义一致。
	reMap, err := s.silenceRegexps(ctx, since)
	if err != nil {
		return nil, fmt.Errorf("读取静默: %w", err)
	}
	raw, _ := json.Marshal(reMap)

	// 2) 漏斗总量：一次扫窗口内触发事件，同时算「被抑制」「缺 app 标签」「缺 cluster」
	err = s.db.QueryRow(ctx, `
		SELECT count(*)::int,
		       count(*) FILTER (WHERE EXISTS (
		           SELECT 1 FROM core_alert_silences s
		           WHERE e.at >= s.starts_at AND e.at <= s.ends_at
		             AND (s.rule_pattern = '' OR e.rule_name ~ (($2::jsonb) ->> s.rule_pattern))
		             AND (s.team = '' OR e.busi_group_id = s.team)
		             AND (s.label_key = '' OR COALESCE(e.labels ->> s.label_key, '') = s.label_value)
		       ))::int,
		       count(*) FILTER (WHERE e.app_id = '')::int,
		       count(*) FILTER (WHERE COALESCE(e.labels ->> 'cluster', '') = '')::int
		FROM core_alert_events e
		WHERE e.status = 'firing' AND e.at >= $1`, since, string(raw),
	).Scan(&m.Funnel.AlertEvents, &m.Funnel.Silenced, &m.missingApp, &m.missingDim)
	if err != nil {
		return nil, fmt.Errorf("统计触发事件: %w", err)
	}

	// 3) 建单数与合并数：证据孤儿单不算「建单」，否则漏斗的每一步都在自欺
	if err := s.db.QueryRow(ctx, `
		SELECT count(*)::int FROM core_tickets
		WHERE created_at >= $1 AND source <> 'alert_evidence'`, since).Scan(&m.Funnel.Tickets); err != nil {
		return nil, fmt.Errorf("统计建单: %w", err)
	}
	if err := s.db.QueryRow(ctx, `
		SELECT count(*)::int FROM core_tickets
		WHERE merged_into IS NOT NULL AND merged_at >= $1`, since).Scan(&m.Funnel.Merged); err != nil {
		return nil, fmt.Errorf("统计合并: %w", err)
	}

	// 4) 按规则下钻：事件 / 被抑制 一条 SQL，建单数另一条，在 Go 里合并
	type ruleRow struct {
		Events, Silenced, Tickets int
	}
	byRule := map[string]*ruleRow{}
	rows, err := s.db.Query(ctx, `
		SELECT e.rule_name,
		       count(*)::int,
		       count(*) FILTER (WHERE EXISTS (
		           SELECT 1 FROM core_alert_silences s
		           WHERE e.at >= s.starts_at AND e.at <= s.ends_at
		             AND (s.rule_pattern = '' OR e.rule_name ~ (($2::jsonb) ->> s.rule_pattern))
		             AND (s.team = '' OR e.busi_group_id = s.team)
		             AND (s.label_key = '' OR COALESCE(e.labels ->> s.label_key, '') = s.label_value)
		       ))::int
		FROM core_alert_events e
		WHERE e.status = 'firing' AND e.at >= $1
		GROUP BY e.rule_name`, since, string(raw))
	if err != nil {
		return nil, fmt.Errorf("按规则统计: %w", err)
	}
	for rows.Next() {
		var name string
		r := &ruleRow{}
		if err := rows.Scan(&name, &r.Events, &r.Silenced); err != nil {
			rows.Close()
			return nil, err
		}
		byRule[name] = r
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = s.db.Query(ctx, `
		SELECT a.rule_name, count(DISTINCT a.ticket_id)::int
		FROM core_ticket_alerts a
		JOIN core_tickets t ON t.id = a.ticket_id
		WHERE t.created_at >= $1 AND t.source <> 'alert_evidence'
		GROUP BY a.rule_name`, since)
	if err != nil {
		return nil, fmt.Errorf("按规则统计建单: %w", err)
	}
	for rows.Next() {
		var name string
		var n int
		if err := rows.Scan(&name, &n); err != nil {
			rows.Close()
			return nil, err
		}
		if byRule[name] == nil {
			byRule[name] = &ruleRow{}
		}
		byRule[name].Tickets = n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	for name, r := range byRule {
		m.ByRule = append(m.ByRule, RuleMetric{RuleName: name, Events: r.Events, Silenced: r.Silenced, Tickets: r.Tickets})
	}
	// 事件多的排前面；同数量按名字稳定排序，避免每次刷新顺序乱跳
	sort.Slice(m.ByRule, func(i, j int) bool {
		if m.ByRule[i].Events != m.ByRule[j].Events {
			return m.ByRule[i].Events > m.ByRule[j].Events
		}
		return m.ByRule[i].RuleName < m.ByRule[j].RuleName
	})
	if len(m.ByRule) > 20 {
		m.ByRule = m.ByRule[:20]
	}

	// 5) 按类别下钻（求值后的 fault_class 才有意义，空的不列）
	rows, err = s.db.Query(ctx, `
		SELECT a.fault_class, count(DISTINCT a.ticket_id)::int
		FROM core_ticket_alerts a
		JOIN core_tickets t ON t.id = a.ticket_id
		WHERE t.created_at >= $1 AND a.fault_class <> '' AND t.source <> 'alert_evidence'
		GROUP BY a.fault_class
		ORDER BY 2 DESC`, since)
	if err != nil {
		return nil, fmt.Errorf("按类别统计: %w", err)
	}
	for rows.Next() {
		var c ClassMetric
		if err := rows.Scan(&c.FaultClass, &c.Tickets); err != nil {
			rows.Close()
			return nil, err
		}
		m.ByClass = append(m.ByClass, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// 6) 健康度：孤儿单滞留（US-703 的一半）
	if err := s.db.QueryRow(ctx, `
		SELECT count(*)::int,
		       COALESCE(EXTRACT(EPOCH FROM now() - min(created_at)) / 3600, 0)::float8
		FROM core_tickets
		WHERE source = 'alert_evidence' AND merged_into IS NULL
		  AND status IN ('open', 'in_progress')`,
	).Scan(&m.Health.OrphansOpen, &m.Health.OrphanOldestHours); err != nil {
		return nil, fmt.Errorf("统计孤儿单: %w", err)
	}
	if m.Funnel.AlertEvents > 0 {
		m.Health.MissingAppRate = ratio(m.missingApp, m.Funnel.AlertEvents)
		m.Health.MissingDimRate = ratio(m.missingDim, m.Funnel.AlertEvents)
	}

	// 7) 低置信合并与锚点升级（US-703 与 PRD 05 待办 #7）
	//
	// 低置信：merge_decision 里 low_confidence=true 的实例。这个字段是本次的
	// 最近一次决策，只统计"最近一次靠 namespace 兜底"的实例 —— 够回答
	// "现在有多少活实例是弱兜底来的"，不追求历史全量（那需要事件表）。
	if err := s.db.QueryRow(ctx, `
		SELECT count(*)::int FROM core_incidents
		WHERE status = 'open'
		  AND (merge_decision ->> 'low_confidence') = 'true'`,
	).Scan(&m.Health.LowConfidence); err != nil {
		return nil, fmt.Errorf("统计低置信合并: %w", err)
	}
	// 锚点升级次数：窗口内活动的实例上的累加值（anchor_up_count 见迁移 0043）
	if err := s.db.QueryRow(ctx, `
		SELECT COALESCE(sum(anchor_up_count), 0)::int FROM core_incidents
		WHERE updated_at >= $1`, since).Scan(&m.Health.AnchorUpCount); err != nil {
		return nil, fmt.Errorf("统计锚点升级: %w", err)
	}

	m.Notes = []string{
		"「被合并」目前只统计证据孤儿单并入宿主（merged_into）；incident 合并要等 M1。",
		"误抑制率 / 合并准确率需要人工标记「并错了 / 不该抑制」，入口还没做，这里不给估算值。",
		"「被抑制」按事件发生时刻是否落在静默窗口内判定，不看静默当前是否生效。",
		"「缺 cluster 率」是硬边界缺失的占比（US-205）：cluster 缺失时引擎会静默回退或不合并，这里把它显式暴露出来。",
	}
	return m, nil
}

// ratio 安全求比：分母为 0 时返回 0（不是 NaN）。
//
// 抽成函数是为了让"除零"这一条能被测试钉住 —— 度量最怕口径含糊，
// 而这个值会直接乘以 100 显示在页面上，NaN 会渲染成"NaN%"。
func ratio(part, total int) float64 {
	if total <= 0 {
		return 0
	}
	return float64(part) / float64(total)
}

// silenceRegexps 把窗口内可能覆盖到的静默的 glob 模式转成正则（pattern → regexp）。
// 只转出现的模式；同一个模式被多条静默复用时只转一次。
func (s *Server) silenceRegexps(ctx context.Context, since time.Time) (map[string]string, error) {
	rows, err := s.db.Query(ctx, `
		SELECT DISTINCT rule_pattern FROM core_alert_silences
		WHERE ends_at >= $1 AND rule_pattern <> ''`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		if re, ok := globToRegexp(p); ok {
			out[p] = re
		}
	}
	return out, rows.Err()
}

// globToRegexp 把 Go path.Match 的 glob 转成等价正则（整串匹配）。
//
// 语义必须与建单侧一致 —— 那边用 path.Match。只要有一处不一致，度量就会和实际
// 建单行为对不上，而这正是这组数字的用途。ok=false 表示模式无法转换（如 [ 不闭合），
// 调用方应跳过它（宁可少算，也不要算错）。
func globToRegexp(pattern string) (string, bool) {
	// 必须按 rune 走：按字节会把中文拆成单字节再逐字节转义，正则就成了乱码
	rs := []rune(pattern)
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(rs); i++ {
		c := rs[i]
		switch c {
		case '*':
			b.WriteString(".*")
		case '?':
			b.WriteString(".")
		case '[':
			// 找配对的 ]，原样搬进正则（path.Match 的区间语法与正则一致）
			j := i + 1
			for j < len(rs) && rs[j] != ']' {
				j++
			}
			if j >= len(rs) {
				return "", false
			}
			b.WriteString(string(rs[i : j+1]))
			i = j
		case '\\':
			i++
			if i >= len(rs) {
				return "", false
			}
			b.WriteString(regexp.QuoteMeta(string(rs[i])))
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString("$")
	// 再校验一次：path.Match 能编译的模式，正则也必须能编译
	if _, err := path.Match(pattern, ""); err != nil {
		return "", false
	}
	re := b.String()
	if _, err := regexp.Compile(re); err != nil {
		return "", false
	}
	return re, true
}
