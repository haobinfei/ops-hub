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
	// 反推结果的可信下限：比这更早的异常说明指标一直在越界（阈值设置问题），
	// 不是这次故障的起点，标记为不可信
	symptomMaxAge = 6 * time.Hour
	// range query 步长：与告警引擎的默认评估周期一致，再小就只是噪声
	symptomStep = 30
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

// ResolveSymptomStart 反推一张工单里每条告警的症状起点并落库。
//
// 反推不出来的一律留 NULL——**宁可不给也不给错的**，模型会把错误起点
// 当事实，比没有起点更糟。
func (s *Service) ResolveSymptomStart(ctx context.Context, ticketID string) {
	if s.cfg.MetricsURL == "" || s.cfg.RulesDir == "" {
		return
	}
	var team string
	if err := s.db.QueryRow(ctx,
		`SELECT team_name FROM core_tickets WHERE id = $1`, ticketID).Scan(&team); err != nil {
		return
	}
	team = strings.TrimSpace(team)
	if team == "" {
		return
	}

	rules, err := s.rulesForTeam(team)
	if err != nil {
		logx.Errorf("反推症状起点失败（读规则）ticket=%s team=%s: %v", ticketID, team, err)
		return
	}
	byName := make(map[string]alertengine.Rule, len(rules))
	for _, r := range rules {
		if name := strings.TrimSpace(r.Name); name != "" {
			byName[name] = r
		}
	}

	rows, err := s.db.Query(ctx, `
		SELECT id::text, rule_name, COALESCE(fired_at, first_seen)
		FROM core_ticket_alerts WHERE ticket_id = $1`, ticketID)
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
			// 指标在可信窗口之前就已越界：不是这次的故障起点。
			// 落成 symptom_source='persistent'——ask 会把「6 小时前就已越界」
			// 直接写给模型，让它先怀疑阈值/长期状态，而不是硬凑一个根因。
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
		if _, err := s.db.Exec(ctx, `
			UPDATE core_ticket_alerts
			SET symptom_started_at = $2, symptom_source = 'rule_expr', rule_for_seconds = $3
			WHERE id = $1::uuid`, r.id, *onset, int(rule.For.Seconds())); err != nil {
			logx.Errorf("写入症状起点失败 alert=%s: %v", r.id, err)
			continue
		}
		resolved++
	}
	if resolved > 0 || persistent > 0 {
		logx.Infof("症状起点反推 ticket=%s：%d/%d 条成功，%d 条判定为持续越界（%s 前就已异常）",
			ticketID, resolved, len(todo), persistent, symptomMaxAge)
	} else if len(todo) > 0 {
		logx.Infof("症状起点反推 ticket=%s：0/%d 条（规则未匹配或表达式无法拆解）", ticketID, len(todo))
	}

	// 顺带校准排队时间：建单时按固定延迟排上，那时还不知道规则的 for。
	s.calibrateQueue(ctx, ticketID, matched)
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
		"检查 ALERT_RULES_DIR 是否挂载、规则名与本单 rule_name 是否一致",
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
func (s *Service) calibrateQueue(ctx context.Context, ticketID string, matched []alertengine.Rule) {
	if len(matched) == 0 {
		return
	}
	d := queueDelay(matched)
	tag, err := s.db.Exec(ctx, `
		UPDATE rca_finding f
		SET not_before = f.created_at + make_interval(secs => $2::double precision)
		FROM core_tickets t
		WHERE f.ticket_id = t.id
		  AND f.ticket_id = $1
		  AND f.status = 'pending'
		  AND f.trigger = 'auto'
		  AND t.severity <> 'S1'`,
		ticketID, int(d.Seconds()))
	if err != nil {
		logx.Errorf("校准排队时间失败 ticket=%s: %v", ticketID, err)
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
func (s *Service) rulesForTeam(team string) ([]alertengine.Rule, error) {
	all, err := s.loadRules()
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

// findOnset 在 [触发-30m, 触发] 区间找第一个满足条件的时刻。
//
// 多个 series（如同一规则命中多个 pod）取最早的——整条告警的起点由最先
// 出问题的那个实例决定。
//
// 第二个返回值 persistent 表示「扫到了越界样本，但起点比 symptomMaxAge 还早」。
// 这种告警**不能**按「反推失败」处理：它说明指标一直在越界，本次根本没有
// 新的故障起点。把这个判断显式告诉模型，结论会从「调大 limit」变成
// 「阈值配错、不是故障」。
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
	// 早于可信下限说明指标一直在越界，不是这次故障的起点。
	// 这个事实本身有价值，交给调用方标记成 persistent，而不是当作「没查到」。
	if firedAt.Sub(*earliest) > symptomMaxAge {
		return nil, true
	}
	return earliest, false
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
