package rca

// 症状起点反推。
//
// 告警的触发时间是「条件持续满足 for 之后」才产生的：
//
//	触发时间 = 指标开始异常 + 规则 for 时长 + 评估周期对齐偏差
//
// 各规则 for 从 0 到 10 分钟不等，所以不同规则的触发先后**不能**直接当
// 因果顺序（S3 的磁盘 for=5m 可能比 S1 的 5xx for=1m 晚触发，但它才是原因）。
//
// 做法：拿规则的 expr 拆出「表达式 + 比较符 + 阈值」，对
// [触发时间-30m, 触发时间] 拉 range query，找第一个越界的样本点。
//
// 与 portal 的差异：规则不再走 alertd 的 HTTP 接口，直接读挂载的规则目录
// （与 alertd/core 同一份 ConfigMap）。少一个运行时依赖，接口口径也一致。

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/haobinfei/ops-hub/internal/alertengine"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

const (
	// 回看窗口：覆盖最长的 for（10m）+ 评估周期，留足余量
	symptomLookback = 30 * time.Minute
	// 反推结果的可信下限（**已废弃**，见下）。
	//
	// ⚠️ 保留这个名字是因为 prompt / 文档里还引着"6 小时"这个说法，
	// 但它**不参与任何判定**：反推只看 symptomLookback（30 分钟），
	// 所以"起点早于 6 小时"这个条件根本构造不出来（30m < 6h 恒成立）。
	// 2026-12-10 发现该判据使整个 persistent 分支不可达 —— 详见 findOnset 的注释。
	//
	// 真正的问题是"看多远"：要判断"指标是不是一直在越界"，必须回看到
	// 比 6 小时更长的地方，而 range query 拉 6 小时 × 30s 步长的点数
	// 是很贵的（1200 点/series）。所以现在的做法是**不猜那个 6 小时**，
	// 改为直接回答"我们看的这一段里，越界点是不是就在起点"。
	symptomMaxAge = 6 * time.Hour
	// range query 步长：与告警引擎的默认评估周期一致，再小就只是噪声
	symptomStep = 30
	// 起点"贴到窗口边界"的容忍度：越界点在 from 之后这么久以内，
	// 就认为它其实更早就越界了（只是我们没往回看）。
	//
	// 取 2 个步长：单点抖动/采样对齐不会误判，而"整段都在越界"必然命中。
	symptomEdgeSlack = 2 * symptomStep * time.Second
)

// qlCompareRe 拆 `<expr> <op> <number>`。expr 的最后一段一定是比较运算。
//
// 必须用**贪婪**的 `(.+)`：PromQL 的标签匹配器里有 `!=`、`=~`，
// 非贪婪会在 `{code!="200"} > 5` 这种表达式上把 `!=` 当成比较符，
// 把表达式截成半截。贪婪匹配会尽量吃满，回溯到最后一个合法比较符。
var qlCompareRe = regexp.MustCompile(`(?s)^(.+)\s*(>=|<=|==|!=|>|<)\s*(-?[0-9]+(?:\.[0-9]+)?(?:[eE][-+]?[0-9]+)?)\s*$`)

// qlCondition 从 expr 里拆出的判定条件。
type qlCondition struct {
	Expr      string
	Op        string
	Threshold float64
}

// parseQLCondition 拆不出条件就返回 false——调用方跳过这条告警，
// 不猜、不用默认阈值。
func parseQLCondition(ql string) (qlCondition, bool) {
	m := qlCompareRe.FindStringSubmatch(strings.TrimSpace(ql))
	if m == nil {
		return qlCondition{}, false
	}
	th, err := strconv.ParseFloat(m[3], 64)
	if err != nil {
		return qlCondition{}, false
	}
	return qlCondition{Expr: strings.TrimSpace(m[1]), Op: m[2], Threshold: th}, true
}

func (c qlCondition) matches(v float64) bool {
	switch c.Op {
	case ">":
		return v > c.Threshold
	case ">=":
		return v >= c.Threshold
	case "<":
		return v < c.Threshold
	case "<=":
		return v <= c.Threshold
	case "==":
		return v == c.Threshold
	case "!=":
		return v != c.Threshold
	}
	return false
}

// rangeFnRe 匹配**区间函数**：这类函数返回的是"某个时间窗内的变化量/统计量"，
// 而不是某个瞬时值。US-505 要处理的正是它们。
//
// 为什么它们是特殊的一类：`increase(x[5m]) > 0` 在时刻 T 成立，说明的是
// 「[T-5m, T] 这 5 分钟里 x 涨过」—— 指标真正开始变化可能在 T 之前任何
// 位置（甚至就在 T-5m 那一刻，只是恰好那点被算进窗口）。所以反推出的
// "第一个越界样本点"对这类表达式而言**只是上界**，真实起点最多早一个窗口。
//
// 用 `\b` 卡词边界：不加的话 `derivative` 会被 `deriv` 命中（前缀匹配），
// 而它其实是另一个函数 —— 判据宁可漏认（漏认只是少一句提示），
// 不可错认（错认会给模型一句不成立的不确定性说明，反而干扰判断）。
var rangeFnRe = regexp.MustCompile(`(?i)\b(increase|delta|idelta|irate|rate|deriv|changes|resets)\s*\(`)

// rangeSelectorRe 取区间函数的窗口长度，如 `[5m]` / `[1h30m]`。
// 只取紧跟在方括号里的 Prometheus 时长写法。
var rangeSelectorRe = regexp.MustCompile(`\[((?:\d+)(?:ms|[smhdwy])(?:\d+(?:ms|[smhdwy]))*)\]`)

// isRangeExpr 判断表达式是不是区间函数（US-505）。
//
// 判据取"出现区间函数名"而不是"解析出窗口长度"：窗口可能写成变量或
// 嵌套表达式，解析不到不代表它不是区间函数。只要它**是**区间函数，
// 那句"起点可能更早"的不确定性说明就成立。
func isRangeExpr(expr string) bool {
	return rangeFnRe.MatchString(expr)
}

// rangeWindowOf 取表达式里最长的区间窗口长度；取不到返回 0。
//
// 取"最长"而不是"第一个"：多数表达式只有一个窗口，嵌套时（如
// `increase(sum_over_time(x[1h])[5m])`）外层的 5m 会先被匹配到，
// 但真正决定"能往回错多久"的是内层最长的那个。取最长是保守估计，
// 而保守正是这里需要的方向 —— 宁可把不确定性说大一点。
func rangeWindowOf(expr string) time.Duration {
	var longest time.Duration
	for _, m := range rangeSelectorRe.FindAllStringSubmatch(expr, -1) {
		if d := parsePromDuration(m[1]); d > longest {
			longest = d
		}
	}
	return longest
}

// parsePromDuration 解析 Prometheus 的时长写法（1h30m / 5m / 90s / 1d）。
//
// 不能用 time.ParseDuration：它只认到 h，而 PromQL 还有 d（天）/ w（周）/
// y（年）—— 用标准库解析 `[1d]` 会直接报错，于是"取不到窗口"，
// 而取不到时我们只能退回一句含糊的话（见 rangeWindowText）。
func parsePromDuration(s string) time.Duration {
	var total time.Duration
	num := 0
	hasNum := false
	for i := 0; i < len(s); {
		// 数字部分
		j := i
		for j < len(s) && s[j] >= '0' && s[j] <= '9' {
			j++
		}
		if j == i {
			// 既不是数字也不是合法单位 → 整串放弃，不猜
			return 0
		}
		num = 0
		hasNum = true
		for _, ch := range s[i:j] {
			num = num*10 + int(ch-'0')
		}
		// 单位部分（ms 优先于 m）
		rest := s[j:]
		switch {
		case strings.HasPrefix(rest, "ms"):
			total += time.Duration(num) * time.Millisecond
			i = j + 2
		case strings.HasPrefix(rest, "s"):
			total += time.Duration(num) * time.Second
			i = j + 1
		case strings.HasPrefix(rest, "m"):
			total += time.Duration(num) * time.Minute
			i = j + 1
		case strings.HasPrefix(rest, "h"):
			total += time.Duration(num) * time.Hour
			i = j + 1
		case strings.HasPrefix(rest, "d"):
			total += time.Duration(num) * 24 * time.Hour
			i = j + 1
		case strings.HasPrefix(rest, "w"):
			total += time.Duration(num) * 7 * 24 * time.Hour
			i = j + 1
		case strings.HasPrefix(rest, "y"):
			total += time.Duration(num) * 365 * 24 * time.Hour
			i = j + 1
		default:
			return 0
		}
	}
	if !hasNum {
		return 0
	}
	return total
}

// rangeWindowText 把区间窗口念成人话，供 prompt 用；取不到时说"一个区间窗口"。
//
// 为什么不在这里写具体分钟数：取不到时就该老实说"说不出具体多久"，
// 编一个数字（比如默认 5 分钟）会让模型把一个我们没查过的值当事实 ——
// 那正是 US-505 要避免的那类"给错了还不如不给"。
func rangeWindowText(expr string) string {
	d := rangeWindowOf(expr)
	if d <= 0 {
		return "一个区间窗口"
	}
	// 用 humanizeDuration 而不是 humanizeSeconds：后者给的是 "5m"（给 for 用的
	// 紧凑写法），而这句话是写给模型读的中文，要的是「5 分钟」。
	return humanizeDuration(d)
}

// ResolveSymptomStart 反推一张工单里每条告警的症状起点并落库。
//
// 反推不出来的一律留 NULL——**宁可不给也不给错的**，模型会把错误起点
// 当事实，比没有起点更糟。
func (s *Service) ResolveSymptomStart(ctx context.Context, ticketID string) {
	s.resolveSymptomStartScoped(ctx, ticketID, "")
}

// resolveSymptomStartScoped 是 ResolveSymptomStart 的作用域版：
// incidentID 非空时覆盖该实例下全部成员工单的告警（实例级调查的事实包
// 取的是整组告警，症状起点也必须落在整组上，只算宿主单那几条等于
// 对同一次故障给出不完整的「最早起点」）。
func (s *Service) resolveSymptomStartScoped(ctx context.Context, ticketID, incidentID string) {
	if s.cfg.MetricsURL == "" || s.rulesSrc == nil {
		return
	}
	// 规则按团队取，实例下可能有多个团队。取所有成员的团队并集：
	// 少了别的团队的规则，那些告警的名字匹配不上 → 起点留 NULL。
	var teams []string
	if incidentID != "" {
		rows, err := s.db.Query(ctx, `
			SELECT DISTINCT team_name FROM core_tickets
			WHERE incident_id = $1::uuid AND team_name <> ''`, incidentID)
		if err != nil {
			return
		}
		for rows.Next() {
			var t string
			if err := rows.Scan(&t); err == nil {
				teams = append(teams, strings.TrimSpace(t))
			}
		}
		rows.Close()
	} else {
		var team string
		if err := s.db.QueryRow(ctx,
			`SELECT team_name FROM core_tickets WHERE id = $1`, ticketID).Scan(&team); err != nil {
			return
		}
		if t := strings.TrimSpace(team); t != "" {
			teams = append(teams, t)
		}
	}
	var nonEmpty []string
	for _, t := range teams {
		if t != "" {
			nonEmpty = append(nonEmpty, t)
		}
	}
	if len(nonEmpty) == 0 {
		return
	}

	byName := make(map[string]alertengine.Rule)
	for _, team := range nonEmpty {
		rules, err := s.rulesForTeam(ctx, team)
		if err != nil {
			logx.Errorf("反推症状起点失败（读规则）ticket=%s incident=%s team=%s: %v",
				ticketID, incidentID, team, err)
			continue
		}
		for _, r := range rules {
			if name := strings.TrimSpace(r.Name); name != "" {
				byName[name] = r
			}
		}
	}

	alertSQL := `SELECT id::text, rule_name, COALESCE(fired_at, first_seen) FROM core_ticket_alerts WHERE ticket_id = $1`
	alertArg := ticketID
	if incidentID != "" {
		// 整组告警（同 AlertsByIncident 的口径：按 incident 而非按宿主单）
		alertSQL = `SELECT ta.id::text, ta.rule_name, COALESCE(ta.fired_at, ta.first_seen)
			FROM core_ticket_alerts ta
			JOIN core_tickets t ON t.id = ta.ticket_id
			WHERE t.incident_id = $1::uuid`
		alertArg = incidentID
	}
	rows, err := s.db.Query(ctx, alertSQL, alertArg)
	if err != nil {
		return
	}
	type row struct {
		id      string
		rule    string
		firedAt time.Time
	}
	var todo []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.rule, &r.firedAt); err != nil {
			continue
		}
		todo = append(todo, r)
	}
	rows.Close()

	resolved := 0
	persistent := 0
	matched := make([]alertengine.Rule, 0, len(todo))
	for _, r := range todo {
		// 单条反推给 10 秒上限：VM 慢的时候不能让 prepare 卡住整轮，
		// 到期的调查还在等着跑（反推只是增强证据，不是前置条件）。
		rule, ok := byName[strings.TrimSpace(r.rule)]
		if !ok {
			continue
		}
		matched = append(matched, rule)
		cond, ok := parseQLCondition(rule.Expr)
		if !ok {
			continue
		}
		qctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		onset, isPersistent := s.findOnset(qctx, cond, r.firedAt)
		cancel()
		if onset == nil {
			if !isPersistent {
				continue
			}
			// 这一整段（回看窗内）指标都在越界：本轮没有可用的故障起点。
			// 落成 symptom_source='persistent'——ask 会把「至少这一段一直在
			// 越界」写给模型，让它先怀疑阈值/长期状态，而不是硬凑一个根因。
			//
			// ⚠️ 措辞必须与判据一致：我们只回看了 symptomLookback（30 分钟），
			// 所以只能说"至少这 30 分钟"，不能说"6 小时前就已越界"——
			// 后者是原实现在注释里写、但代码从未验证过的一句话。
			if _, err := s.db.Exec(ctx, `
				UPDATE core_ticket_alerts
				SET symptom_started_at = NULL, symptom_source = 'persistent', rule_for_seconds = $2
				WHERE id = $1::uuid`, r.id, int(rule.For.Seconds())); err != nil {
				logx.Errorf("写入持续越界标记失败 alert=%s: %v", r.id, err)
				continue
			}
			persistent++
			continue
		}
		// US-505：区间函数（increase/delta/rate 这类）反推出的起点只是
		// **窗口内的第一个越界点**，真实起点可能更早，最长早一个区间窗长度。
		// 落成 range_expr 让 prompt 把这条不确定性告诉模型，而不是让它
		// 把一个偏晚的时刻当精确值用（那会让"原因早于症状"这类判断出错）。
		source := "rule_expr"
		if isRangeExpr(cond.Expr) {
			source = "range_expr"
		}
		if _, err := s.db.Exec(ctx, `
			UPDATE core_ticket_alerts
			SET symptom_started_at = $2, symptom_source = $3, rule_for_seconds = $4
			WHERE id = $1::uuid`, r.id, *onset, source, int(rule.For.Seconds())); err != nil {
			logx.Errorf("写入症状起点失败 alert=%s: %v", r.id, err)
			continue
		}
		resolved++
	}
	if resolved > 0 || persistent > 0 {
		logx.Infof("症状起点反推 ticket=%s：%d/%d 条成功，%d 条判定为持续越界（回看窗 %s 内一直异常）",
			ticketID, resolved, len(todo), persistent, symptomLookback)
	} else if len(todo) > 0 {
		logx.Infof("症状起点反推 ticket=%s：0/%d 条（规则未匹配或表达式无法拆解）", ticketID, len(todo))
	}

	// 顺带校准排队时间：建单时按固定延迟排上，那时还不知道规则的 for。
	s.calibrateQueue(ctx, ticketID, incidentID, matched)
}

// 排队时长的边界：下限 60 秒（再短等于没等），上限 180 秒
// （再长值班人已经在处理了，AI 还在等）。
const (
	queueMinDelay = 60 * time.Second
	queueMaxDelay = 180 * time.Second
	// defaultEvalSeconds 引擎评估周期的兜底值（与 alertd 默认 interval 一致）。
	defaultEvalSeconds = 30
)

// noRuleMetaWarnAt 上次打印「拿不到规则元数据」的时间（Unix 秒），用于节流。
//
// 为什么专门记这一条：按规则 for 校准排队时长是「等级联告警并进来再分析」
// 的全部依据。规则源里一条都匹配不到时，排队会**静默**退化成固定时长，
// 表现只是「分析结论老是只看到第一条告警」。这类静默退化比报错难查得多。
var noRuleMetaWarnAt atomic.Int64

func warnNoRuleMeta(ticketID string, want []string, got int) {
	now := time.Now().Unix()
	if now-noRuleMetaWarnAt.Load() < 600 {
		return
	}
	noRuleMetaWarnAt.Store(now)
	logx.Infof("排队校准拿不到规则元数据 ticket=%s（本单 %d 条规则，规则源返回 %d 条）："+
		"排队退化成固定时长，等不到 for 更长的级联告警。"+
		"检查规则中心是否有生效版本、规则名与本单 rule_name 是否一致",
		ticketID, len(want), got)
}

// queueDelay 按本单涉及的规则算排队时长。
//
// 规则 for 是「条件持续满足多久才触发」，eval 是评估周期；最坏情况下条件
// 在两次评估之间开始满足，所以「指标异常 → 告警发出」的上界是 for + eval。
// 排队至少要等这么久，才可能等到 for 更长的同类告警。
func queueDelay(rules []alertengine.Rule) time.Duration {
	maxFor := 0
	for _, r := range rules {
		if v := int(r.For.Seconds()); v > maxFor {
			maxFor = v
		}
	}
	d := time.Duration(maxFor+defaultEvalSeconds) * time.Second
	if d < queueMinDelay {
		return queueMinDelay
	}
	if d > queueMaxDelay {
		return queueMaxDelay
	}
	return d
}

// calibrateQueue 用实际匹配到的规则校准排队到期时间（双向）。
//
// 只校准「自动触发且非 S1」的 pending：
//   - 手动触发是用户的显式动作，排到 90 秒后才跑等于点了没反应；
//   - S1 已经在烧，先给一版初步判断比等证据更值钱；
//   - 已经开跑的改时间没有意义。
func (s *Service) calibrateQueue(ctx context.Context, ticketID, incidentID string, matched []alertengine.Rule) {
	if len(matched) == 0 {
		return
	}
	d := queueDelay(matched)
	// 作用域：实例级 finding 按 incident_id 定位（宿主单上可能还挂着
	// 工单级的 pending，按 ticket_id 校准会把它一起改了 —— 那是另一条
	// 调查，排期不该被本组的规则 for 影响）。
	scope := "f.ticket_id = $1"
	scopeArg := ticketID
	if incidentID != "" {
		scope = "f.incident_id = $1::uuid"
		scopeArg = incidentID
	}
	tag, err := s.db.Exec(ctx, `
		UPDATE rca_finding f
		SET not_before = f.created_at + make_interval(secs => $2::double precision)
		FROM core_tickets t
		WHERE f.ticket_id = t.id
		  AND `+scope+`
		  AND f.status = 'pending'
		  AND f.trigger = 'auto'
		  -- S1 不排队：已经在烧了，先给一版初步判断比等证据更值钱
		  AND t.severity <> 'S1'`,
		scopeArg, int(d.Seconds()))
	if err != nil {
		logx.Errorf("校准排队时间失败 ticket=%s incident=%s: %v", ticketID, incidentID, err)
		return
	}
	if tag.RowsAffected() > 0 {
		logx.Infof("排队时间按规则校准 ticket=%s → %s", ticketID, d)
	}
}

// rulesForTeam 取某团队的规则。
//
// 组内一条都没有时退回全量：规则里的 team 会被 namespace 路由改写，
// 组名也可能在上游改过；而规则名是全局唯一的标识，按名字匹配照样成立。
// 宁可按名字多匹配几条，也不要让整单反推集体失效——那会让排队永久
// 退化成固定时长，且只在日志里留一行。
func (s *Service) rulesForTeam(ctx context.Context, team string) ([]alertengine.Rule, error) {
	all, err := s.loadRules(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]alertengine.Rule, 0, len(all))
	for _, r := range all {
		if strings.TrimSpace(r.TeamName) == team {
			out = append(out, r)
		}
	}
	if len(out) == 0 {
		logx.Warnf("症状反推：团队 %q 没有匹配的告警规则，退回全量按规则名匹配", team)
		return all, nil
	}
	return out, nil
}

// findOnset 在 [触发-symptomLookback, 触发] 区间找第一个满足条件的时刻。
//
// 多个 series（如同一规则命中多个 pod）取最早的——整条告警的起点由最先
// 出问题的那个实例决定。
//
// 第二个返回值 persistent 表示「**这一整段里指标一直在越界**」
// （扫到的最早越界点贴着回看窗起点，说明真正的起点在我们没看到的地方）。
// 这种告警不能按「反推失败」处理：它说明指标长期越界，本次可能根本没有
// 新的故障起点。把这个判断显式告诉模型，结论会从「调大 limit」变成
// 「阈值配错、不是故障」。
//
// ⚠️ **2026-12-10 修正了一个真实缺陷**：原来这里判的是
// `firedAt.Sub(*earliest) > symptomMaxAge`（6 小时），而本函数只在
// [firedAt-30m, firedAt] 里取样 —— 30 分钟永远不可能大于 6 小时，
// 于是这个分支**恒为 false**，写 symptom_source='persistent' 的语句
// 从不执行，prompt 里那句「指标在 6 小时前就已越界」也就从不出现。
// 也就是说：PRD 03 第 13 条把它当作已实现功能列着，而它一行都没跑过。
//
// 现在的判据回答的是**我们真的能回答的问题**："在我看的这 30 分钟里，
// 越界是不是从窗口起点就开始了"。是的话，真实起点最早只可能更早 ——
// 这是上界，不是精确值，所以 prompt 里的措辞必须相应地写成"至少这一段"，
// 而不是继续宣称"6 小时"（那会是一句我们没查过的话）。
func (s *Service) findOnset(ctx context.Context, cond qlCondition, firedAt time.Time) (*time.Time, bool) {
	from := firedAt.Add(-symptomLookback)
	// 指标只保留 14 天，但这里只需要 30 分钟；不设上限也不会越界
	q := strings.TrimRight(s.cfg.MetricsURL, "/") + "/api/v1/query_range?" + url.Values{
		"query": {cond.Expr},
		"start": {strconv.FormatInt(from.Unix(), 10)},
		"end":   {strconv.FormatInt(firedAt.Unix(), 10)},
		"step":  {strconv.Itoa(symptomStep)},
	}.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, q, nil)
	if err != nil {
		return nil, false
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, false
	}

	var out struct {
		Data struct {
			Result []struct {
				Values [][2]json.RawMessage `json:"values"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&out); err != nil {
		return nil, false
	}

	var earliest *time.Time
	for _, series := range out.Data.Result {
		for _, pair := range series.Values {
			ts, val, ok := parseSample(pair)
			if !ok || !cond.matches(val) {
				continue
			}
			if earliest == nil || ts.Before(*earliest) {
				t := ts
				earliest = &t
			}
			break // 同一 series 内已经找到第一个越界点
		}
	}
	if earliest == nil {
		return nil, false
	}
	// 越界点贴着回看窗起点 → 这一整段都在越界，真实起点早于我们看得到的范围。
	// 这个事实本身有价值，交给调用方标记成 persistent，而不是当作「没查到」。
	if onsetIsPersistent(*earliest, from) {
		return nil, true
	}
	return earliest, false
}

// onsetIsPersistent 判断"这一整段都在越界"（US-503/505 相关，见 findOnset）。
//
// **抽成纯函数是为了能被测试真正钉住**。原来这段判据内联在 findOnset 里，
// 而 findOnset 要打 HTTP（VM range query），没法在单测里跑 —— 于是测试
// 只能去断言常量之间的关系（"容忍度 < 回看窗"），**挡不住判据形态被改回去**。
// 注入验证实测到了这一点：把判据换成旧的 `firedAt.Sub(*earliest) > symptomMaxAge`
// 之后，那些断言常量的测试**依然全绿**（常量没动），而缺陷已经回归。
//
// 判据本身：扫到的最早越界点落在 [from, from+symptomEdgeSlack] 内，
// 就认为它在窗口起点之前就已经越界了（我们只是没往回看那么远）。
//
// 之所以用"贴着起点"而不是"早于某个绝对时长"：后者在 30 分钟的回看窗里
// 永远不成立（前置条件：6h > 30m），整条判定等于不存在。
func onsetIsPersistent(earliest, from time.Time) bool {
	if earliest.IsZero() {
		return false
	}
	// 越界点早于窗口起点理论上不可能（查询区间就是 [from, firedAt]），
	// 但 VM 的采样对齐可能让它略早 —— 那同样属于"整段都在越界"。
	if earliest.Before(from) {
		return true
	}
	return earliest.Sub(from) <= symptomEdgeSlack
}

// parseSample 解析 [时间戳, "值"] 这一对。值是字符串形式，
// 可能带科学计数法或 NaN（VM 对不完整数据的表示）。
func parseSample(pair [2]json.RawMessage) (time.Time, float64, bool) {
	var ts float64
	if err := json.Unmarshal(pair[0], &ts); err != nil {
		return time.Time{}, 0, false
	}
	var raw string
	if err := json.Unmarshal(pair[1], &raw); err != nil {
		return time.Time{}, 0, false
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return time.Time{}, 0, false
	}
	return time.Unix(int64(ts), 0), v, true
}
