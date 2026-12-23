package core

// 订阅视图（PRD 02 · E3 / US-301 / US-302 / US-306）。
//
// 研发收到"你负责的东西受影响了"之后，需要一个地方能**点进去看** ——
// 否则他还是会来问运维，订阅就只是个更吵的通知渠道。
//
// 「我负责的」怎么定义（用户 2026-12-10 拍板）：**按我所属的团队**。
// 代码里 app 的归属是 `platform.io/owner` 标签，值就是团队名（如 serving-team），
// 而 namespace → 团队的归属表 `core_team_ns` 也早就有（Iam 页可维护）。
// 不建 user↔app 订阅表：那要多一张表、一套页面、一套权限，而归属链已经现成。
//
// 口径仍然放纯函数（PRD 02 §0 #11）：
//   ① 一处实现，前端不再自己推；② "谁受影响了"弄错在页面上看不出来。

import (
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"time"
)

// SubscriptionScope 是"这次故障与我的关系"。
//
// 刻意**只有两档**，没有"疑似相关"这种模糊档：
// 模棱两可的关系会让研发反复点进来又发现不关他的事，比不通知更烦人。
// 关系由 namespace / app_id 是否命中我的团队决定（见 MatchesTeam）。
const (
	// ScopeMine 表示这次故障的受影响对象里**有我的**（namespace 归我团队，或 app_id 就是我的）。
	ScopeMine = "mine"
	// ScopeOther 表示这个实例与我无关 —— 不发给我，也不在我的列表里。
	ScopeOther = "other"
)

// IncidentScope 判断一次故障与"我的团队"的关系。
//
// 输入是这次故障**受影响对象的 namespace / app_id 集合**，以及
// namespace→团队 的归属映射与 app 的 owner 值。
// 这是不带集群维度的兼容入口（按通配逻辑查）；带集群的路径走 incidentScopeBy。
//
// 判定顺序有意如此：
//  1. namespace 命中我的团队 → mine（最硬的依据，见 PRD 02 §0 #3）
//  2. app_id 命中我的团队名 → mine（app_id 有时就是服务/团队标识）
//  3. owner 命中我的团队 → mine（owner 标签是团队名的正源）
//  4. 都不命中 → other
//
// **不能用模糊匹配**：曾经想过做前缀匹配（"serving" 命中 "serving-team"），
// 那会让 "serving" 和 "serving-test" 互相串台 —— 研发看到别人的故障，
// 或者看不到自己的。做成精确匹配 + 显式列出所有依据，错了能查。
func IncidentScope(nsTeam map[string]string, myTeams []string, namespaces, appIDs, owners []string) string {
	pairs := make([]clusterNS, 0, len(namespaces))
	for _, ns := range namespaces {
		pairs = append(pairs, clusterNS{Namespace: ns})
	}
	return incidentScopeBy(teamScopes{wild: nsTeam}, myTeams, pairs, appIDs, owners)
}

// incidentScopeBy 是带集群维度的 IncidentScope：按 (cluster, namespace) 查归属。
func incidentScopeBy(sc teamScopes, myTeams []string, namespaces []clusterNS, appIDs, owners []string) string {
	mine := toSet(myTeams)
	if len(mine) == 0 {
		// 我不属于任何团队 → 什么都看不到。
		// **不能退化成"看全部"** —— 那是最容易犯的错（"反正没团队"就全给）。
		return ScopeOther
	}
	for _, ns := range namespaces {
		if ns.Namespace != "" && mine[sc.TeamOf(ns.Cluster, ns.Namespace)] {
			return ScopeMine
		}
	}
	for _, a := range appIDs {
		if mine[a] {
			return ScopeMine
		}
	}
	for _, o := range owners {
		if mine[o] {
			return ScopeMine
		}
	}
	return ScopeOther
}

// toSet 把字符串切片转成集合（去空、去重）。
// 空串必须丢掉：团队名不会为空，但上游漏填时会出现 ""，而 "" 命中任何空值。
func toSet(list []string) map[string]bool {
	out := make(map[string]bool, len(list))
	for _, s := range list {
		s = strings.TrimSpace(s)
		if s != "" {
			out[s] = true
		}
	}
	return out
}

// SubscriberActions 是订阅者在这个实例上**能做**的事（US-302）。
//
// 写成纯函数是因为这是一条**权限边界**：判断散落在各处时，
// 迟早出现"页面按钮藏了但接口允许"或反过来。列出来就能被测试钉住。
type SubscriberActions struct {
	CanComment bool `json:"can_comment"` // 能评论
	CanFollow  bool `json:"can_follow"`  // 能关注
	CanClaim   bool `json:"can_claim"`   // 能申请接手
	// 以下三项对订阅者恒为 false，显式写出来是为了让前端不必"猜为什么按钮没了"，
	// 也是给接口层一个可断言的常量。
	CanChangeStatus bool `json:"can_change_status"` // 改状态（解决/关闭）
	CanSplit        bool `json:"can_split"`         // 合并 / 拆分
	CanAdoptRCA     bool `json:"can_adopt_rca"`     // 采纳根因结论
}

// ActionsForSubscriber 返回订阅者的能力边界。
//
// 三个前提都要成立，缺一条就不能给按钮：
//   - isMine：这次故障确实关他的事。**与我无关的故障上连评论都不给** ——
//     否则任何一个研发都能在别人的故障上留言，等于把只读视图变成公共留言板。
//   - hasTicket：这次故障下**有我团队的动作对象**（一张没关闭的单）。
//     没有它，动作没有落点：申请接手要挂在一张单上才有人处理，
//     留痕也要有单可写。
//   - canWrite：**调用者本人在这张单的团队上真的有评论/申请权**
//     （ticket:write 或 ticket:comment）。这一条是后补的，起因是一个真实缺陷：
//     只读角色（readonly）有 ticket:read，于是他能进订阅视图、能看到行，
//     而 can_claim 却按"这行关他的事"下发成 true —— 他点下去得到 403。
//     这正是本函数要防的"安慰剂按钮"，只是漏掉了**调用者权限**这一维：
//     前两条说的都是"这一行是什么"，第三条才是"你是谁"。
//
// CanFollow 恒为 false：**关注功能至今没有实现**（没有表、没有接口、没有界面）。
// 让它返回 true 是在接口契约里写一句做不到的承诺 —— 以后有人照着它做界面，
// 会得到一个点了没反应的按钮。功能落地了再打开这一位。
func ActionsForSubscriber(isMine, hasTicket, canWrite bool) SubscriberActions {
	if !isMine || !hasTicket || !canWrite {
		return SubscriberActions{}
	}
	return SubscriberActions{CanComment: true, CanClaim: true}
}

// ActionsNote 是"为什么按钮是灰的"这句话，后端拼、前端只显示（PRD 02 §0 #11）。
//
// 必须给理由的原因：不能操作的三种情况（与我无关 / 没有落点单 / 我没有权限）
// 在界面上长得一模一样（都是一排没有按钮的空格子）。留白会让人以为页面坏了，
// 而"与你无关"和"你没有权限"是两件完全不同的事 —— 后者可以让管理员去加权限，
// 前端自己推不出来哪个才是原因（权限是按团队判的，全局 caps 说不准）。
func ActionsNote(isMine, hasTicket, canWrite bool) string {
	if !isMine {
		return "这次故障与你所在的团队无关"
	}
	if !hasTicket {
		return "这次故障下没有你团队还开着的单"
	}
	if !canWrite {
		return "你的角色在这个团队上没有评论 / 申请接手的权限"
	}
	return ""
}

// NotifyLevel 是订阅者该收到的事件档位（US-306：只收「受影响了 / 已恢复」）。
//
// 根因层的处置细节（谁在处理、怎么处理的、RCA 跑了什么）**不进订阅者的通知** ——
// 研发不需要看运维的操作过程，只需要知道"开始受影响了"和"恢复了"。
//
// 这里把 notify 的事件类型映射过来。返回 true 表示这个类型该发给订阅者。
func NotifyLevel(kind string) bool {
	switch kind {
	case "firing": // 受影响了
		return true
	case "resolved": // 已恢复
		return true
	}
	// update（影响面扩大）/ escalated（升级给研发）：
	//   update 是给**一线**的（研发已被第一条通知过，扩大面不该再打扰）
	//   escalated 是升级动作本身；研发在那时收到的通知由通知侧的角色决定，
	//   不属于"订阅"这一层。
	return false
}

// AffectedItem 是"我的受影响对象"里的一项（US-301 要求列出来）。
type AffectedItem struct {
	Kind  string `json:"kind"`  // namespace / app
	Value string `json:"value"` // 具体值
}

// MyAffected 挑出**属于我团队**的受影响对象（只列我的，不列别人的）。
//
// 只列我的很重要：把别人的 namespace 也列出来，研发会以为自己受影响，
// 跑过去发现不是 —— 这正是"通知一次故障影响 10 个 app"最容易被误解的地方。
// 按 kind → value 稳定排序，让同一个实例每次渲染顺序一致。
func MyAffected(nsTeam map[string]string, myTeams []string, namespaces, appIDs []string) []AffectedItem {
	pairs := make([]clusterNS, 0, len(namespaces))
	for _, ns := range namespaces {
		pairs = append(pairs, clusterNS{Namespace: ns})
	}
	return myAffectedBy(teamScopes{wild: nsTeam}, myTeams, pairs, appIDs)
}

// myAffectedBy 是带集群维度的 MyAffected。
func myAffectedBy(sc teamScopes, myTeams []string, namespaces []clusterNS, appIDs []string) []AffectedItem {
	mine := toSet(myTeams)
	if len(mine) == 0 {
		return []AffectedItem{}
	}
	out := make([]AffectedItem, 0, 4)
	for _, ns := range namespaces {
		if ns.Namespace != "" && mine[sc.TeamOf(ns.Cluster, ns.Namespace)] {
			out = append(out, AffectedItem{Kind: "namespace", Value: ns.Namespace})
		}
	}
	for _, a := range appIDs {
		if a != "" && mine[a] {
			out = append(out, AffectedItem{Kind: "app", Value: a})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].Value < out[j].Value
	})
	// 去重（同一个 ns 可能在多条告警里都出现）
	dedup := out[:0]
	var last AffectedItem
	for i, it := range out {
		if i > 0 && it == last {
			continue
		}
		dedup = append(dedup, it)
		last = it
	}
	return dedup
}

// SubscriptionRow 是订阅视图的一行（US-301 的字段）。
type SubscriptionRow struct {
	IncidentID     string `json:"incident_id"`
	AnchorRuleID   string `json:"anchor_rule_id"`
	AnchorRuleName string `json:"anchor_rule_name"`
	Status         string `json:"status"`
	StatusLabel    string `json:"status_label"`
	// DurationSecs 是故障已持续的秒数（已恢复的实例算到 resolved 时刻为止）。
	DurationSecs int    `json:"duration_secs"`
	DurationText string `json:"duration_text"`
	// MyAffected 是**我的**受影响对象（不含别人的）。
	MyAffected []AffectedItem `json:"my_affected"`
	// Severity 是仍在响的工单里最严重的级别。
	Severity string `json:"severity,omitempty"`
	// OpenedAt / ResolvedAt 给前端排序与显示用（时间线是只读的另一个入口）。
	OpenedAt   time.Time  `json:"opened_at"`
	ResolvedAt *time.Time `json:"resolved_at,omitempty"`
	// Actions 是订阅者能做/不能做的事（US-302），后端下发，前端不再推。
	Actions SubscriberActions `json:"actions"`
	// ActionsNote 是"为什么没有按钮"的一句话（后端拼，前端只显示）。
	// 空串表示"有按钮，不需要解释"。见 ActionsNote。
	ActionsNote string `json:"actions_note,omitempty"`
	// TicketID 是这次故障里**我团队的那张单**（申请接手 / 看时间线的落点）。
	//
	// 为什么必须有：US-301 要求"只读时间线"，而时间线在工单上；
	// US-302 的"申请接手"也要挂在具体一张单上，否则运维收到通知也不知道该转哪张。
	// 为空表示这个故障下没有我团队的、还开着的单（例如单已全部关闭）——
	// 这时 Actions 会全是 false，前端不显示按钮（见 ActionsForSubscriber）。
	TicketID   string `json:"ticket_id,omitempty"`
	TicketCode string `json:"ticket_code,omitempty"`
}

// DurationText 把持续时长说成人话。
//
// 秒级不显示（"运行中 8 秒"没有信息量）；>= 1 天给天数。
// **不显示毫秒**：故障时长看的是量级，"1.837 小时"是假精确。
//
// 与工单页的 since() 同口径（分钟/小时/天三档），
// 差别是这里由后端算 —— 前端算的话，"持续多久"会随浏览器时钟漂移。
func DurationText(secs int) string {
	if secs < 0 {
		// 负数是时钟不同步（服务器与浏览器、或 resolved_at 早于 opened_at）。
		// 不显示 "-3 分钟"：那看着像系统坏了；说"刚刚"并让人去查数据。
		return "刚刚"
	}
	if secs < 60 {
		return "刚发生"
	}
	m := secs / 60
	if m < 60 {
		return strconv.Itoa(m) + " 分钟"
	}
	h := m / 60
	if h < 24 {
		if rem := m % 60; rem > 0 {
			return strconv.Itoa(h) + " 小时 " + strconv.Itoa(rem) + " 分"
		}
		return strconv.Itoa(h) + " 小时"
	}
	d := h / 24
	if rem := h % 24; rem > 0 {
		return strconv.Itoa(d) + " 天 " + strconv.Itoa(rem) + " 小时"
	}
	return strconv.Itoa(d) + " 天"
}

// SubscriptionStatusLabel 是实例状态在订阅视图里的说法。
//
// 与值班侧的 open/placed 不同，研发关心的是"还在受影响吗 / 好了吗"：
//   - open     → 还在受影响
//   - resolved → 已恢复
//   - closed   → 已结束（人工收口，通常意味着这次判定被否掉了）
//
// 未知状态原样返回，**不猜**成一个看起来像结论的词。
func SubscriptionStatusLabel(status string) string {
	switch status {
	case IncidentOpen:
		return "还在受影响"
	case IncidentResolved:
		return "已恢复"
	case IncidentClosed:
		return "已结束"
	}
	return status
}

// BuildSubscriptionRow 组装订阅视图的一行。
//
// 放在这里（而不是 handler 里）是为了让"时长怎么算""状态怎么说""按钮给不给"
// 能被测试钉住 —— 这些算错都不会报错，只是数字悄悄不对、按钮悄悄点了没用。
//
// canWrite 是**调用者本人**在这个团队上有没有评论/申请权（ticket:write 或
// ticket:comment）。它不能由 isMine 推出来：isMine 说的是"这行关他的事"，
// 而"他有没有权限动手"是另一维（只读角色两者都为真时仍然不能动手）。
func BuildSubscriptionRow(incID, ruleID, ruleName, status, severity string,
	openedAt time.Time, resolvedAt *time.Time, now time.Time,
	myAffected []AffectedItem, ticketID, ticketCode string, canWrite bool) SubscriptionRow {
	dur := durationSecs(openedAt, resolvedAt, now)
	// 能进这一行就说明关他的事（isMine）；hasTicket 决定按钮有没有落点；
	// canWrite 决定他本人有没有这个权限（三者缺一都不给按钮）。
	hasTicket := ticketID != ""
	return SubscriptionRow{
		IncidentID:     incID,
		AnchorRuleID:   ruleID,
		AnchorRuleName: ruleName,
		Status:         status,
		StatusLabel:    SubscriptionStatusLabel(status),
		DurationSecs:   dur,
		DurationText:   DurationText(dur),
		MyAffected:     myAffected,
		Severity:       severity,
		OpenedAt:       openedAt,
		ResolvedAt:     resolvedAt,
		TicketID:       ticketID,
		TicketCode:     ticketCode,
		Actions:        ActionsForSubscriber(true, hasTicket, canWrite),
		ActionsNote:    ActionsNote(true, hasTicket, canWrite),
	}
}

// durationSecs 算持续时长。
//
// 已恢复的实例算到恢复时刻为止 —— 否则一个昨天恢复的故障今天显示成
// "持续 30 小时"，研发会以为它还在蔓延。这是订阅视图最容易被弄错的地方：
// 值班侧看的是"开了多久"（含恢复后未收口的尾巴），研发看的是"我被影响了多久"。
func durationSecs(openedAt time.Time, resolvedAt *time.Time, now time.Time) int {
	end := now
	if resolvedAt != nil {
		end = *resolvedAt
	}
	if end.Before(openedAt) {
		return 0
	}
	return int(end.Sub(openedAt).Seconds())
}

// openTicket 是"还开着的单"的最小信息（订阅视图挑落点用）。
type openTicket struct {
	ID   string `json:"id"`
	Code string `json:"code"`
	Team string `json:"team"`
}

// pickMyTicket 从一次故障下**还开着的单**里，挑一张属于我团队的作为动作落点。
//
// 为什么必须挑"我团队的"：运维收到"张伟申请接手"的通知后要转派，
// 转的必须是**张伟团队该管的那张单**。随便给一张别人团队的单，
// 运维要么转错人，要么得自己去猜 —— 申请通知就白发了。
//
// 挑不到就返回空 id：说明这个故障下没有我能接的单（全关了，或全不归我）。
// 返回空**不是错误**，但会关掉全部操作按钮（见 ActionsForSubscriber），
// 而不是给一个点了没反应的按钮。
//
// team 一并返回：调用方要用它判"我在这张单的团队上有没有写权限"。
// 权限必须按**这张单的团队**判 —— 按"我所属的任意团队"判会在
// "团队 A 有权限、单却属于团队 B"时给一个点了 403 的按钮（口径两处不一致）。
//
// err 只有在 jsonb 解不开时才有值。调用方**必须记日志**：
// 解析失败和"没我的单"在页面上长得一模一样（按钮都不显示），
// 不留痕的话上游数据坏了会被当成"这次故障与我无关"。
//
// 顺序：刻意不做"最新优先"之类的排序 —— 实际一个故障下属于同团队的开着的单
// 通常只有一张；多张时取 DB 给出的第一张，保持可复现。
func pickMyTicket(raw []byte, myTeams []string) (id, code, team string, err error) {
	tickets, err := parseOpenTickets(raw)
	if err != nil {
		return "", "", "", err
	}
	mine := toSet(myTeams)
	for _, t := range tickets {
		if mine[t.Team] && t.ID != "" {
			return t.ID, t.Code, t.Team, nil
		}
	}
	return "", "", "", nil
}

// parseOpenTickets 解 jsonb 数组。解不开返回错误 —— 由调用方记日志，
// **不能返回空数组当"没有单"**：那会把上游数据坏掉伪装成"这故障与我无关"。
func parseOpenTickets(raw []byte) ([]openTicket, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var out []openTicket
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}
