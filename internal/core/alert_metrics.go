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
// 「误抑制率 / 合并准确率」（US-702）由人工标记算出来（core_merge_feedback，
// 见 feedback.go 的口径说明）：无样本时**返回 null 而不是 100%** ——
// 没人标记不等于没问题，这个区别是这组数字可信的前提。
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

// RuleTicketMetric 是按锚点规则下钻的一行（建单口径）。
type RuleTicketMetric struct {
	RuleID   string `json:"rule_id"`
	RuleName string `json:"rule_name"`
	Tickets  int    `json:"tickets"`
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

	ByRule        []RuleMetric       `json:"by_rule"`
	ByRuleTickets []RuleTicketMetric `json:"by_rule_tickets"`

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
		// MergeAccuracy 是合并准确率（US-702）。**无样本时 rate 为 null**，
		// 页面必须显示"暂无标记"而不是 100% —— 谁都没标过的时候显示满分，
		// 等于告诉所有人"不用标了"，然后这个功能就死了。
		MergeAccuracy MergeAccuracy `json:"merge_accuracy"`
		// SilenceAccuracy 是误抑制率（US-702）。同样无样本时为 null。
		SilenceAccuracy SilenceAccuracy `json:"silence_accuracy"`
		// SplitCount 是窗口内被人工拆走的单数（US-105）。它不进任何"率"，
		// 只作为一个信号：拆分多 = 引擎在系统性误并，或者页面按钮被误用。
		SplitCount int `json:"split_count"`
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
		// 派生结论（US-205）：**是否超阈值由后端给出**，前端只显示。
		//
		// 这里把结论挂在度量响应上而不是让前端再拉一次配置接口：
		// 数值与判定必须是同一时刻的同一份数据，否则会出现
		// "页面值 25%、阈值 20%，却显示正常"（因为两次请求落在 sweep 前后）。
		//
		// ⚠️ 不能直接往缓存里的 m 上挂 Quality —— 缓存能活 2 分钟，
		// 而状态表在这期间可能已经翻转（比如刚发了恢复通知）。
		// 用一层包装，让缓存只承载纯数值。
		writeJSON(w, http.StatusOK, alertMetricsResponse{
			AlertMetrics: m,
			Quality:      s.qualityStatusOrEmpty(r),
		})
	})(w, r)
}

// alertMetricsResponse 在度量结果上补一个派生结论字段。
//
// 用嵌入而不是改 AlertMetrics 结构：后者会被缓存持有，
// 往里塞"随状态表变化"的字段就会出现缓存与事实不一致。
type alertMetricsResponse struct {
	*AlertMetrics
	// Quality 是各条数据质量阈值规则的当前判定（可能为空：未配置/库读不到）。
	// 为空时前端必须显示"未配置阈值告警"，而不是当成"一切正常"。
	Quality []QualityStatus `json:"quality"`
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
		WindowDays:    days,
		Since:         since.Format(time.RFC3339),
		GeneratedAt:   time.Now().Format("2006-01-02 15:04:05"),
		ByRule:        []RuleMetric{},
		ByRuleTickets: []RuleTicketMetric{},
	}

	// 1) 静默 → 正则映射：Postgres 没有 glob，规则模式在 Go 里转成正则后按行查 jsonb。
	//    这也保证与 path.Match（建单侧判定）语义一致。
	//
	// ⚠️ 下面几处 join 静默表用的是 `e.team_name`，**不是** `e.busi_group_id`：
	// core_alert_events 的那一列在迁移 0023 就改名了（同批改的还有 core_tickets
	// 的 busi_group_id → team_name）。写旧名不会报"列不存在"以外的任何提示，
	// 症状是整条 SQL 报错、接口只回一句"度量查询失败"。
	// 2026-12-11 生产实测抓到过：/api/v1/alerts/metrics 500，三处都是旧名。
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
		             AND (s.team = '' OR e.team_name = s.team)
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
		             AND (s.team = '' OR e.team_name = s.team)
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

	// 5) 按锚点规则下钻
	rows, err = s.db.Query(ctx, `
		SELECT i.anchor_rule_id, count(DISTINCT a.ticket_id)::int
		FROM core_ticket_alerts a
		JOIN core_tickets t ON t.id = a.ticket_id
		JOIN core_incidents i ON i.id = t.incident_id
		WHERE t.created_at >= $1 AND i.anchor_rule_id <> '' AND t.source <> 'alert_evidence'
		GROUP BY i.anchor_rule_id
		ORDER BY 2 DESC`, since)
	if err != nil {
		return nil, fmt.Errorf("按规则统计: %w", err)
	}
	for rows.Next() {
		var c RuleTicketMetric
		if err := rows.Scan(&c.RuleID, &c.Tickets); err != nil {
			rows.Close()
			return nil, err
		}
		c.RuleName = s.ruleNameOrID(ctx, c.RuleID)
		m.ByRuleTickets = append(m.ByRuleTickets, c)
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

	// 8) 合并准确率（US-702）—— 分母是「被并入已有实例」的单数。
	//
	// 首单（每个实例 earliest 的那张）不算"被并"：它是自己开出这个实例的，
	// 把它算进分母等于给每个实例白送一次"并对了"，实例越多准确率越虚高 ——
	// 而实例多恰恰说明合并没起作用。用 NOT EXISTS(更早的单) 表达"不是首单"，
	// 与 incident_id 是否为空无关：人工建的单没有 incident，天然被排除。
	var mergeSamples, mergeWrong int
	if err := s.db.QueryRow(ctx, `
		SELECT count(*)::int FROM core_tickets t
		WHERE t.incident_id IS NOT NULL
		  AND t.created_at >= $1
		  AND t.source <> 'alert_evidence'
		  AND EXISTS (
		      SELECT 1 FROM core_tickets p
		      WHERE p.incident_id = t.incident_id
		        AND p.created_at < t.created_at
		  )`, since).Scan(&mergeSamples); err != nil {
		return nil, fmt.Errorf("统计可并单: %w", err)
	}
	// 分子：窗口内标了「并错了」且未撤销的、且**确实落在分母里**的单。
	// 不 join 分母条件的话，标记一张首单也会把准确率拉低 —— 而那
	// 根本不构成"并错"（没有"并"这回事）。
	if err := s.db.QueryRow(ctx, `
		SELECT count(*)::int
		FROM core_merge_feedback f
		JOIN core_tickets t ON t.id = f.ticket_id
		WHERE f.kind = 'merge_wrong' AND f.revoked_at IS NULL
		  AND f.created_at >= $1
		  AND t.incident_id IS NOT NULL
		  AND EXISTS (
		      SELECT 1 FROM core_tickets p
		      WHERE p.incident_id = t.incident_id
		        AND p.created_at < t.created_at
		  )`, since).Scan(&mergeWrong); err != nil {
		return nil, fmt.Errorf("统计误并标记: %w", err)
	}
	m.Health.MergeAccuracy = NewMergeAccuracy(mergeSamples, mergeWrong)

	// 9) 误抑制率（US-702）—— 粒度是**静默条目**，不是被压事件数。
	//    理由见 feedback.go 的 NewSilenceAccuracy 注释：按事件数算，
	//    错得最狠的那条静默会被 800 条正常压制稀释掉。
	//
	// 分母 = 窗口内确实压住过事件的静默条数（与漏斗的「被抑制」同源，
	// 保证"看到有抑制"与"能被评价"是同一批静默）。
	var silEffective, silFlagged, silOrphaned int
	if err := s.db.QueryRow(ctx, `
		SELECT count(*)::int FROM core_alert_silences s
		WHERE EXISTS (
		    SELECT 1 FROM core_alert_events e
		    WHERE e.status = 'firing' AND e.at >= $1 AND e.at >= s.starts_at AND e.at <= s.ends_at
		      AND (s.rule_pattern = '' OR e.rule_name ~ (($2::jsonb) ->> s.rule_pattern))
		      AND (s.team = '' OR e.team_name = s.team)
		      AND (s.label_key = '' OR COALESCE(e.labels ->> s.label_key, '') = s.label_value)
		)`, since, string(raw)).Scan(&silEffective); err != nil {
		return nil, fmt.Errorf("统计生效静默: %w", err)
	}
	// 分子：窗口内标了「不该抑制」且未撤销的静默。**不要求静默现在还生效** ——
	// 一条错静默可能标完就被删了，那恰恰是最该被计入的（它确实错了）。
	if err := s.db.QueryRow(ctx, `
		SELECT count(*)::int FROM core_merge_feedback
		WHERE kind = 'should_not_silence' AND revoked_at IS NULL
		  AND created_at >= $1 AND silence_id IS NOT NULL`, since).Scan(&silFlagged); err != nil {
		return nil, fmt.Errorf("统计误抑制标记: %w", err)
	}
	// 孤儿：标记指向的静默已被删除。这些进不了分母（无法判断当时是否生效），
	// **必须显式露出来** —— 否则删掉一条错静默就能让误抑制率变好。
	if err := s.db.QueryRow(ctx, `
		SELECT count(*)::int FROM core_merge_feedback
		WHERE kind = 'should_not_silence' AND revoked_at IS NULL
		  AND created_at >= $1 AND silence_id IS NULL`,
		since).Scan(&silOrphaned); err != nil {
		return nil, fmt.Errorf("统计孤儿标记: %w", err)
	}
	m.Health.SilenceAccuracy = NewSilenceAccuracy(silEffective, silFlagged, silOrphaned)

	// 10) 拆分次数（US-105）：不进任何率，只是"引擎在系统性误并"的信号。
	if err := s.db.QueryRow(ctx, `
		SELECT COALESCE(sum(split_count), 0)::int FROM core_incidents
		WHERE updated_at >= $1`, since).Scan(&m.Health.SplitCount); err != nil {
		return nil, fmt.Errorf("统计拆分: %w", err)
	}

	m.Notes = []string{
		"「被合并」目前只统计证据孤儿单并入宿主（merged_into）；incident 合并要看「合并准确率」的分母（被并入已有实例的单数）。",
		"合并准确率 = 1 - 被标「并错了」的单 / 被并入已有实例的单。每个实例的首单不计入分母（它没被并过）。",
		"误抑制率 = 被标「不该抑制」的静默条数 / 窗口内确实压住过事件的静默条数。粒度是静默条目，不是被压事件数。",
		"两项都没有样本时显示「暂无标记」，不会当成 100% —— 没人标记不等于没问题。",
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
