package core

// 生成建议所需的**真实数据**（M7~M9 各生成器的输入）。
//
// 全部落在这一处，理由有三：
//  1. 每个输入都是一段 SQL + 一点加工，"取什么"是方案的实质部分，
//     散在八个分支里会让 review 看不到全貌；
//  2. 这些查询都要防"取到空数据却当成功"（空输入会让模型编造），
//     判据统一放这里；
//  3. 将来若要给 rcad 侧做定时生成，这一层可以直接复用。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/haobinfei/ops-hub/internal/core/faulttree"
	"github.com/haobinfei/ops-hub/internal/core/incident"
	"github.com/haobinfei/ops-hub/internal/model"
)

// ruleCoOccurrence 统计与某类别**同时出现**的规则名（US-803 的输入）。
//
// 口径：同一张工单里，既有关联到该类别（通过告警的 fault_class）的告警，
// 又有别的规则 —— 那些规则就是"同时出现"的候选。
//
// 为什么不按时间窗跨单统计：跨单的共现会把"上午的磁盘满"与"下午的发布"
// 算成一次共现，而它们毫无关系。同一张单已经是引擎判过"同一次故障"的集合。
func (s *Server) ruleCoOccurrence(ctx context.Context, classID string) ([]model.CoOccurStat, error) {
	if strings.TrimSpace(classID) == "" {
		return nil, errors.New("缺少 class_id")
	}
	rows, err := s.db.Query(ctx, `
		WITH tickets_of_class AS (
			SELECT DISTINCT a.ticket_id
			FROM core_ticket_alerts a
			WHERE a.fault_class = $1
		)
		SELECT a.rule_name, count(*) AS n
		FROM core_ticket_alerts a
		JOIN tickets_of_class t ON t.ticket_id = a.ticket_id
		WHERE a.rule_name <> '' AND a.fault_class <> $1
		GROUP BY a.rule_name
		ORDER BY n DESC, a.rule_name
		LIMIT 50`, classID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.CoOccurStat{}
	for rows.Next() {
		var c model.CoOccurStat
		if err := rows.Scan(&c.RuleName, &c.Count); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return model.SortCoOccur(out), nil
}

// disambiguationInput 取消歧所需的候选与告警（US-804）。
//
// 候选从**同 merge_key、同时间窗内的活实例**里取：引擎判 ambiguous 的原因是
// "同一台机器上有两个都说得通的实例"，那些实例就是候选。
// 时间窗必须与引擎 linkable 的口径对齐（`incident.Engine.windowFor`）：
// 不卡时间窗的话，同一个 key 半年前开过、今天还在 open 的实例也会被摆到
// 模型面前当候选 —— 模型没有"现在几点"的概念，只会照着候选挑。
//
// ⚠️ 维度是 `core_incidents.dims` 这个 jsonb（**没有** anchor_value 列）——
// 锚点是"用哪个维度定的"（anchor_level），具体值在 dims 里。
// 直接读 anchor_value 会报 `column does not exist`，而这条 SQL 在生成建议时
// 才被执行，平时编译/测试都不会碰到它。
func (s *Server) disambiguationInput(ctx context.Context, ticketID string) ([]model.Candidate, []string, error) {
	if strings.TrimSpace(ticketID) == "" {
		return nil, nil, errors.New("缺少 ticket_id")
	}
	alerts, err := s.ticketAlerts(ctx, ticketID)
	if err != nil {
		return nil, nil, err
	}
	names, err := s.alertRuleNames(ctx, ticketID)
	if err != nil {
		return nil, nil, err
	}
	window := disambiguationWindowFor(names)
	rows, err := s.db.Query(ctx, `
		SELECT i.merge_key, i.anchor_level, i.dims, i.alert_count
		FROM core_incidents i
		WHERE i.status = 'open'
		  AND i.updated_at >= now() - make_interval(secs => $2)
		  AND i.merge_key IN (
		      SELECT DISTINCT i2.merge_key FROM core_incidents i2
		      JOIN core_tickets t ON t.incident_id = i2.id
		      WHERE t.id = $1)
		ORDER BY i.alert_count DESC
		LIMIT 10`, ticketID, int(window.Seconds()))
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	out := []model.Candidate{}
	for rows.Next() {
		var key, level string
		var dims []byte
		var n int
		if err := rows.Scan(&key, &level, &dims, &n); err != nil {
			return nil, nil, err
		}
		out = append(out, model.Candidate{
			Key:  key,
			Dims: dimsText(level, dims),
			Note: fmt.Sprintf("在响告警 %d 条", n),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return out, alerts, nil
}

// disambiguationWindowFor 按这张单涉及的规则名选候选时间窗，口径与引擎
// linkable 对齐（incident.Engine.windowFor）：只要有事件型规则
// （faulttree.IsEventRule）就按事件窗（20m），否则按状态窗（2h）。
//
// 判据取「任一条是事件型 → 短窗」是保守侧：事件告警本身是瞬时的，
// 拿 2 小时去捞同键实例会把不相干的多次事件凑成候选，模型挑错的代价更直接。
//
// 纯函数，便于单测；规则名由调用方用现成的 alertRuleNames 取（它已有
// rule_name 非空 过滤，不另写一份 SQL —— 两份口径迟早会漂）。
func disambiguationWindowFor(ruleNames []string) time.Duration {
	for _, n := range ruleNames {
		if faulttree.IsEventRule(n) {
			return incident.DefaultEventWindow
		}
	}
	return incident.DefaultWindow
}

// dimsText 把 anchor_level + dims(jsonb) 拼成一句给人/模型看的维度描述。
//
// 只显示 anchor_level 对应的那一个维度值（锚点维度），并**排序**保证同一实例
// 每次拼出来一样 —— 顺序不稳会让模型以为"这两次维度不同"。
// dims 解析失败时退回只显示层级名，不编造值。
func dimsText(anchorLevel string, raw []byte) string {
	var m map[string]string
	if err := json.Unmarshal(raw, &m); err != nil || len(m) == 0 {
		return anchorLevel
	}
	if v := strings.TrimSpace(m[anchorLevel]); v != "" {
		return anchorLevel + "=" + v
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+m[k])
	}
	return strings.Join(parts, " ")
}

// verdictInput 取 US-805 的输入。
func (s *Server) verdictInput(ctx context.Context, ticketID string) (model.VerdictInput, error) {
	if strings.TrimSpace(ticketID) == "" {
		return model.VerdictInput{}, errors.New("缺少 ticket_id")
	}
	in := model.VerdictInput{TicketID: ticketID}
	// verdict 与结论正文取**最后一次成功的调查**：重跑过的单要看最新结论，
	// 拿最早那次会让处置建议基于已经作废的判断。
	err := s.db.QueryRow(ctx, `
		SELECT coalesce(verdict,''), coalesce(analysis,'')
		FROM rca_finding
		WHERE ticket_id = $1 AND status = 'done'
		ORDER BY created_at DESC LIMIT 1`, ticketID).Scan(&in.Verdict, &in.Conclusion)
	if err != nil {
		return in, fmt.Errorf("这单还没有完成的根因分析，无法生成处置建议")
	}
	if strings.TrimSpace(in.Verdict) == "" {
		return in, fmt.Errorf("这单的根因分析没有 verdict，无法判断处置方向")
	}
	alertRules, err := s.alertRuleNames(ctx, ticketID)
	if err != nil {
		return in, err
	}
	in.RuleNames = alertRules
	silence, err := s.existingSilences(ctx, alertRules)
	if err != nil {
		return in, err
	}
	in.ExistingSilence = silence
	return in, nil
}

// falsePositiveInput 取 US-806 的输入：一条规则的触发/建单/未跟进统计。
//
// ⚠️ `core_alert_events` **没有 kind 列** —— 触发是用 `status = 'firing'` 表示的
// （见迁移 0006 的 CHECK）。写成 `kind = 'firing'` 会报 column does not exist，
// 而它同样只在生成建议时执行，编译/测试都碰不到。
func (s *Server) falsePositiveInput(ctx context.Context, ruleName string) (model.FalsePosInput, error) {
	if strings.TrimSpace(ruleName) == "" {
		return model.FalsePosInput{}, errors.New("缺少 rule_name")
	}
	in := model.FalsePosInput{RuleName: ruleName, Window: "最近 7 天"}
	// 触发次数从事件表数（那是"起来了几次"的唯一事实来源，见 #11 的注释）。
	if err := s.db.QueryRow(ctx, `
		SELECT count(*) FROM core_alert_events
		WHERE rule_name = $1 AND status = 'firing' AND at > now() - interval '7 days'`,
		ruleName).Scan(&in.Triggered); err != nil {
		return in, err
	}
	// 建单数与"建单后未跟进"数。未跟进的判据：单已 resolved/closed 但
	// root_cause 为空 —— 那正是"人看了、没写结论、就关了"的形态。
	if err := s.db.QueryRow(ctx, `
		SELECT count(DISTINCT a.ticket_id),
		       count(DISTINCT a.ticket_id) FILTER (
		           WHERE t.status IN ('resolved','closed') AND coalesce(t.root_cause,'') = '')
		FROM core_ticket_alerts a
		JOIN core_tickets t ON t.id = a.ticket_id
		WHERE a.rule_name = $1 AND t.created_at > now() - interval '7 days'`,
		ruleName).Scan(&in.TicketN, &in.Ignored); err != nil {
		return in, err
	}
	return in, nil
}

// edgeInput 取 US-807 的输入：类别共现 + 已采纳根因 + 已有边。
func (s *Server) edgeInput(ctx context.Context) (model.EdgeInput, error) {
	snap, err := s.faultTree.Snapshot(ctx)
	if err != nil {
		return model.EdgeInput{}, err
	}
	in := model.EdgeInput{}
	for _, c := range snap.Classes {
		in.ClassIDs = append(in.ClassIDs, c.ID)
		in.ClassLabels = append(in.ClassLabels, c.Name)
	}
	for _, e := range snap.Edges {
		in.Existing = append(in.Existing, e.From+">"+e.To)
	}
	pairs, err := s.classCoOccurrence(ctx)
	if err != nil {
		return in, err
	}
	in.CoOccur = pairs
	roots, err := s.acceptedRoots(ctx)
	if err != nil {
		return in, err
	}
	in.AcceptedRoots = roots
	return in, nil
}

// classCoOccurrence 统计类别对的共现与**方向性依据**（谁先出现）。
//
// 方向只来自告警的 first_seen 先后 —— 共现本身没有方向。
// 只统计**同一张单内**的类别对（与 ruleCoOccurrence 同口径：同一张单
// 已经是"同一次故障"的界定）。
func (s *Server) classCoOccurrence(ctx context.Context) ([]model.ClassPair, error) {
	rows, err := s.db.Query(ctx, `
		SELECT a.fault_class AS fc, b.fault_class AS gc,
		       count(DISTINCT a.ticket_id) AS n,
		       count(DISTINCT a.ticket_id) FILTER (WHERE a.first_seen < b.first_seen) AS a_first
		FROM core_ticket_alerts a
		JOIN core_ticket_alerts b
		  ON a.ticket_id = b.ticket_id AND a.fault_class < b.fault_class
		WHERE a.fault_class <> '' AND b.fault_class <> ''
		GROUP BY a.fault_class, b.fault_class
		HAVING count(DISTINCT a.ticket_id) >= 3
		ORDER BY n DESC
		LIMIT 50`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.ClassPair{}
	for rows.Next() {
		var p model.ClassPair
		if err := rows.Scan(&p.From, &p.To, &p.Count, &p.FromFirst); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return model.SortClassPairs(out), nil
}

// acceptedRoots 取"历史上被采纳过结论的单"的类别对（US-807 权重最高的依据）。
//
// ⚠️ 如实说明**这不是"人确认的因果"**：`core_tickets.root_cause` 是自由文本，
// 数据库里没有任何地方把它映射到类别上。这里能给的是"这张单的根因告警属于哪个
// 类别、症状告警属于哪个类别"—— 是**引擎判的**类别，只是这张单**被人处理过
// 并写了结论**（说明人认可了这次建单确实是一次真故障）。
//
// 选这个口径而不是去结论文本里做 NLP 匹配类别名：后者会把"结论里恰好提到
// 某个类别的中文名"当成因果依据，而人写结论时提某个词往往是在排除它
// （"不是节点问题"）。**取不到的宁可不要，好过取一个意思可能相反的**。
//
// 类别对（root, symptom）作为候选边的方向依据，权重高于共现统计。
func (s *Server) acceptedRoots(ctx context.Context) ([]model.AcceptedRoot, error) {
	rows, err := s.db.Query(ctx, `
		SELECT t.id::text, coalesce(t.root_cause,''),
		       coalesce((SELECT a.fault_class FROM core_ticket_alerts a
		                 WHERE a.ticket_id = t.id AND a.role = 'root' AND a.fault_class <> ''
		                 ORDER BY a.first_seen LIMIT 1), ''),
		       coalesce((SELECT a.fault_class FROM core_ticket_alerts a
		                 WHERE a.ticket_id = t.id AND a.role <> 'root' AND a.fault_class <> ''
		                 ORDER BY a.first_seen LIMIT 1), '')
		FROM core_tickets t
		WHERE coalesce(t.root_cause,'') <> ''
		  AND t.status IN ('resolved','closed')
		ORDER BY t.resolved_at DESC NULLS LAST
		LIMIT 50`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.AcceptedRoot{}
	for rows.Next() {
		var r model.AcceptedRoot
		if err := rows.Scan(&r.TicketID, &r.Note, &r.RootClass, &r.SymptomClass); err != nil {
			return nil, err
		}
		// 两个类别都取不到的单对挖掘没有价值（说不出是哪条边），
		// 但它们不该被静默当成"没有这条记录"—— 计数交给调用方，
		// 这里只保证不把空类别对当成证据塞给模型。
		if r.RootClass == "" && r.SymptomClass == "" {
			continue
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// crossMergeInput 取 US-809 的输入。
//
// 两张单的维度必须真的取到并填进输入：这个建议的**核心判据就是"维度是否相容"**
// （见 CrossMergeAsk 的判断依据第 1 条）。取不到维度时模型只剩下时间与告警文本，
// 而"维度完全不相交"这个最关键的否决条件就无从判断 —— 它会开始凭告警名猜。
func (s *Server) crossMergeInput(ctx context.Context, a, b string) (model.CrossMergeInput, error) {
	if strings.TrimSpace(a) == "" || strings.TrimSpace(b) == "" {
		return model.CrossMergeInput{}, errors.New("跨单合并需要两张单的 id")
	}
	in := model.CrossMergeInput{TicketID: a, OtherTicketID: b}
	for _, tc := range []struct {
		id     string
		dims   *string
		at     *string
		alerts *[]string
	}{
		{a, &in.DimsA, &in.CreatedA, &in.AlertsA},
		{b, &in.DimsB, &in.CreatedB, &in.AlertsB},
	} {
		dims, created, err := s.ticketDims(ctx, tc.id)
		if err != nil {
			return in, fmt.Errorf("读取工单 %s 失败: %w", tc.id, err)
		}
		*tc.dims = dims
		*tc.at = created
		alerts, err := s.ticketAlerts(ctx, tc.id)
		if err != nil {
			return in, err
		}
		*tc.alerts = alerts
	}
	return in, nil
}

// ticketDims 取一张单的维度描述与创建时间。
//
// 优先用**所属实例的维度**（那是引擎判过"同一次故障"的口径：cluster/node/
// service/namespace 四键）；历史单没有 incident_id 时退回告警上的
// fault_class + app_service —— 能力弱一档，但**不能说成没有维度**：
// 前者是"真的没有"，后者是"取不到更强的那份"，混在一起模型会误判。
// 两条路径都拼成人话，且明确标出来源。
func (s *Server) ticketDims(ctx context.Context, ticketID string) (string, string, error) {
	var created time.Time
	if err := s.db.QueryRow(ctx, `
		SELECT created_at FROM core_tickets WHERE id = $1`, ticketID).Scan(&created); err != nil {
		return "", "", err
	}
	at := created.Format("2006-01-02 15:04")

	var level string
	var raw []byte
	err := s.db.QueryRow(ctx, `
		SELECT i.anchor_level, i.dims
		FROM core_tickets t
		JOIN core_incidents i ON i.id = t.incident_id
		WHERE t.id = $1`, ticketID).Scan(&level, &raw)
	if err == nil {
		return dimsText(level, raw), at, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", "", err
	}
	// 没有实例：用告警上的类别与服务名兜底，并**注明来源**，
	// 免得模型把它当成与实例维度等价的东西。
	var class, svc string
	if err := s.db.QueryRow(ctx, `
		SELECT coalesce(fault_class,''), coalesce(app_service,'')
		FROM core_ticket_alerts
		WHERE ticket_id = $1
		ORDER BY (role = 'root') DESC, first_seen LIMIT 1`, ticketID).Scan(&class, &svc); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "（无维度信息：单无实例、也无关联告警）", at, nil
		}
		return "", "", err
	}
	parts := []string{}
	if class != "" {
		parts = append(parts, "fault_class="+class)
	}
	if svc != "" {
		parts = append(parts, "service="+svc)
	}
	if len(parts) == 0 {
		return "（无维度信息）", at, nil
	}
	return strings.Join(parts, " ") + "（无实例，按告警字段兜底）", at, nil
}

// ---------- 共用小查询 ----------

// ticketAlerts 取一张单的告警摘要（规则名 + 值 + 首次出现时间）。
func (s *Server) ticketAlerts(ctx context.Context, ticketID string) ([]string, error) {
	rows, err := s.db.Query(ctx, `
		SELECT rule_name, value, to_char(first_seen, 'MM-DD HH24:MI')
		FROM core_ticket_alerts
		WHERE ticket_id = $1
		ORDER BY first_seen
		LIMIT 30`, ticketID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var name, at string
		var v float64
		if err := rows.Scan(&name, &v, &at); err != nil {
			return nil, err
		}
		out = append(out, fmt.Sprintf("%s = %g（%s）", name, v, at))
	}
	return out, rows.Err()
}

// alertRuleNames 取一张单涉及的规则名（去重）。
func (s *Server) alertRuleNames(ctx context.Context, ticketID string) ([]string, error) {
	rows, err := s.db.Query(ctx, `
		SELECT DISTINCT rule_name FROM core_ticket_alerts
		WHERE ticket_id = $1 AND rule_name <> ''
		ORDER BY rule_name LIMIT 20`, ticketID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// existingSilences 取这些规则已生效的静默（避免重复建议）。
//
// ⚠️ `core_alert_silences` **没有 rule_name 列** —— 静默按 `rule_pattern` 匹配
// （glob，见迁移 0018）。用规则名去等值比 pattern 永远匹配不上，
// 表现是"明明已经有静默了，模型还在建议加静默"。
// 这里把规则名当**候选名**去和 pattern 的 glob 比对（path.Match），
// 与建单侧命中静默的判据同向（那边也是 glob）。
func (s *Server) existingSilences(ctx context.Context, rules []string) ([]string, error) {
	if len(rules) == 0 {
		return nil, nil
	}
	rows, err := s.db.Query(ctx, `
		SELECT DISTINCT rule_pattern FROM core_alert_silences
		WHERE (ends_at IS NULL OR ends_at > now()) AND rule_pattern <> ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	patterns := []string{}
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		patterns = append(patterns, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := []string{}
	for _, p := range patterns {
		for _, r := range rules {
			if ok, err := path.Match(p, r); err == nil && ok {
				out = append(out, p)
				break
			}
		}
	}
	return out, nil
}
