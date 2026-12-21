package notify

// 飞书消息卡片模板。
//
// 为什么用卡片而不是纯文本：告警通知要"一眼看清严重度"。纯文本里
// S1 和 S3 长得一模一样，卡片头部的颜色是唯一能做到这点的东西。
//
// 颜色约定（飞书支持的 template 值）：
//
//	firing        按严重度：S1/S2 → red，S3 → orange，其余 → blue
//	escalated     研发介入：orange（要人动，但不是"系统在烧"）
//	update        影响面扩大：yellow
//	resolved      已恢复：green
//	claim_request 申请接手：blue（请求，不是火警）
//	quality_*     数据质量告警/恢复：orange / green（无实例，不是故障）
//	anchor_up     锚点升级：orange（换方向，不是"在烧"）
//
// 自愈终态（三条按"线上被动了没有"排序，这是值班最需要一眼分清的事）：
//
//	remediation_failed      动作未生效，线上未被改动 → orange
//	remediation_rolled_back 动作已生效且没变好       → red
//	remediation_escalated   已提级 S1               → red
//
// 卡片结构：header(标题+颜色) → 关键字段 → 受影响清单 → 底部提示。
// 自愈终态没有受影响清单（那已由原故障的告警说过），有 Note（失败原因/验收摘要）。

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// feishuPayload 组装 webhook 请求体。secret 非空时附带签名。
func feishuPayload(msg Message, secret string, ts int64) map[string]any {
	body := map[string]any{
		"msg_type": "interactive",
		"card":     feishuCard(msg),
	}
	if strings.TrimSpace(secret) != "" {
		body["timestamp"] = fmt.Sprintf("%d", ts)
		body["sign"] = FeishuSign(secret, ts)
	}
	return body
}

func feishuCard(msg Message) map[string]any {
	elements := make([]any, 0, 4)

	// 关键字段：类别 / 严重度 / 时间。用两列排版（飞书 fields 会自动分列）
	fields := make([]any, 0, 3)
	if msg.Category != "" {
		fields = append(fields, feishuField("类别", msg.Category))
	}
	if msg.Severity != "" {
		fields = append(fields, feishuField("严重度", msg.Severity))
	}
	if !msg.At.IsZero() {
		fields = append(fields, feishuField("时间", msg.At.Format("01-02 15:04")))
	}
	if len(fields) > 0 {
		elements = append(elements, map[string]any{"tag": "div", "fields": fields})
	}

	// 正文：一句话说清"发生了什么、影响谁"
	if msg.Body != "" {
		elements = append(elements, map[string]any{
			"tag":  "div",
			"text": map[string]any{"tag": "lark_md", "content": msg.Body},
		})
	}

	// Note 是"这次事件说明了什么变化"（如锚点升级的"由 X 升为 Y"）。
	// 单独一块加粗显示而不是拼进 Body：它是这条通知里唯一要看的信息，
	// 混在长句里读的人会跳过 —— 而跳过这条等于这次通知白发了。
	if msg.Note != "" {
		elements = append(elements, map[string]any{
			"tag":  "div",
			"text": map[string]any{"tag": "lark_md", "content": "**" + msg.Note + "**"},
		})
	}

	// 受影响清单单列一块，最多 10 个 —— 卡片要能一眼看完，不是给人翻页的
	list := msg.Affected
	if msg.Kind == KindUpdate && len(msg.NewAff) > 0 {
		list = msg.NewAff
	}
	if len(list) > 0 {
		elements = append(elements, map[string]any{"tag": "hr"})
		elements = append(elements, map[string]any{
			"tag":  "div",
			"text": map[string]any{"tag": "lark_md", "content": feishuAffectedList(list, msg.Kind)},
		})
	}

	// 底部：入口按钮 + 说明。没有 URL 就不放按钮（别给一个点不动的按钮）
	if msg.URL != "" {
		elements = append(elements, map[string]any{
			"tag": "action",
			"actions": []any{map[string]any{
				"tag":  "button",
				"text": map[string]any{"tag": "plain_text", "content": feishuButtonText(msg)},
				"type": "primary",
				"url":  msg.URL,
			}},
		})
	}
	elements = append(elements, map[string]any{
		"tag": "note",
		"elements": []any{map[string]any{
			"tag":     "plain_text",
			"content": feishuFooter(msg),
		}},
	})

	return map[string]any{
		// wide_screen_mode：不开启的话卡片被压成窄条，受影响清单会折行折得很乱
		"config": map[string]any{"wide_screen_mode": true},
		"header": map[string]any{
			"template": feishuColor(msg),
			"title":    map[string]any{"tag": "plain_text", "content": feishuTitle(msg)},
		},
		"elements": elements,
	}
}

func feishuField(label, value string) map[string]any {
	return map[string]any{
		"is_short": true,
		"text":     map[string]any{"tag": "lark_md", "content": fmt.Sprintf("**%s**\n%s", label, value)},
	}
}

// feishuTitle 是卡片标题。要让值班在通知列表里就能判断"要不要现在看"。
func feishuTitle(msg Message) string {
	prefix := map[Kind]string{
		KindFiring:         "故障",
		KindUpdate:         "影响扩大",
		KindEscalated:      "研发介入",
		KindResolved:       "已恢复",
		KindClosed:         "已收口",
		KindClaimRequest:   "申请接手",
		KindQualityAlert:   "数据质量",
		KindQualityRecover: "数据质量恢复",
		KindAnchorUp:       "锚点升级",
		// 自愈三条：前缀必须让人在通知列表里分清"没跑成 / 跑了没解决 / 已提级"。
		// 一律写"自愈"的话，三条长得一样 —— 而它们的后续动作完全不同
		// （重批 / 回滚 / 换研发接手）。
		KindRemediationFailed:     "自愈未完成",
		KindRemediationRolledBack: "需要回滚",
		KindRemediationEscalated:  "自愈失败·已提级",
	}[msg.Kind]
	if prefix == "" {
		// ⚠️ 落到这里说明有人在 notify.Kind 里加了值但忘了登记标题 ——
		// 页面上会显示成"通知 · xxx"，看不出是什么事。**不能静默兜底成
		// "通知"就完事**：那样新增 kind 忘记登记在测试里是看不出来的
		// （TestEveryKindHasTitle 就是为它加的）。这里显式用 kind 本值兜住，
		// 至少让人在日志/卡片里看到原始值是什么。
		prefix = string(msg.Kind)
		if prefix == "" {
			prefix = "通知"
		}
	}
	name := msg.RootName
	if name == "" {
		name = msg.RootID
	}
	return fmt.Sprintf("%s · %s", prefix, name)
}

// feishuButtonText 是卡片按钮上的字。
//
// 不能一律写"查看故障实例"：申请接手通知指向的是**工单**不是实例，
// 按钮说"查看故障实例"会让人以为点进去是实例页。按钮文案与实际目标不符，
// 是那种"每次都有人点错、但没人报 bug"的问题。
//
// 数据质量告警同理：它指向告警页的度量区，那里既没有实例也没有工单，
// 说"查看故障实例"会让人在实例列表里白找一圈。
func feishuButtonText(msg Message) string {
	switch msg.Kind {
	case KindClosed:
		return "查看故障实例并复盘"
	case KindClaimRequest:
		return "去处理这张工单"
	case KindQualityAlert, KindQualityRecover:
		return "查看降噪度量"
	case KindAnchorUp:
		// 锚点升级要人去看的是"这次故障现在是什么"，入口是实例详情 ——
		// 不能沿用默认的"查看故障实例"吗？可以，但那句读起来像"去看一眼"
		// 而不是"这里有变化"。按钮是唯一的行动指引，值得说清。
		return "查看这次故障的新锚点"
	case KindRemediationFailed, KindRemediationRolledBack, KindRemediationEscalated:
		// 三条自愈终态都指向**工单**：动作记录、失败原因、验收证据、回滚说明
		// 全在工单的处理记录里，实例页上只有告警与症状（看不到 acted 了什么）。
		// 一律写"查看故障实例"会把人送到一个只讲症状的地方，
		// 而他要看的是"平台对我的单做了什么"。
		//
		// 文案按后续动作分：失败要"重批"，回滚要"照说明回滚"，提级要"接手根因"。
		switch msg.Kind {
		case KindRemediationFailed:
			return "去工单重批或人工处理"
		case KindRemediationRolledBack:
			return "去工单看回滚说明"
		default:
			return "去工单接手根因分析"
		}
	}
	return "查看故障实例"
}

// feishuColor 决定卡片头部颜色。这是整个模板里最有信息量的一处。
func feishuColor(msg Message) string {
	switch msg.Kind {
	case KindResolved, KindQualityRecover, KindClosed:
		return "green"
	case KindEscalated, KindQualityAlert, KindAnchorUp:
		// 橙：要人动，但不是"系统在烧"。
		// 锚点升级用橙不用红：红是"立刻处理"，而升级说的是"换个方向处理"。
		return "orange"
	case KindUpdate:
		return "yellow"
	case KindClaimRequest:
		// 蓝：是一条"请求"，不是"系统在烧"。用红色会跟 S1 告警撞色，
		// 值班会开始在真告警里找"这条要不要马上看"。
		return "blue"
	case KindRemediationFailed:
		// 橙：要人动，但不是"系统在烧"。动作没生效 → 线上什么都没变，
		// 严重度只来自原故障本身，而原故障早已用自己的颜色叫过了。
		return "orange"
	case KindRemediationRolledBack:
		// 红：与 failed 分开的唯一理由是**线上被动过了且没变好** ——
		// 这时候"先别再加动作、去看清现状"比"动作没成"紧急一档。
		// 两者同色的话，值班在读标题前分不出该先看哪条。
		return "red"
	case KindRemediationEscalated:
		// 红：已提级 S1，与真 S1 告警同一档 —— 它本来就已经被提成 S1 了。
		return "red"
	}
	switch msg.Severity {
	case "S1", "S2":
		return "red"
	case "S3":
		return "orange"
	default:
		return "blue"
	}
}

func feishuAffectedList(as []Affected, kind Kind) string {
	var b strings.Builder
	if kind == KindUpdate {
		b.WriteString("**本次新增受影响**\n")
	} else {
		b.WriteString(fmt.Sprintf("**受影响应用（%d）**\n", len(as)))
	}
	max := 10
	for i, a := range as {
		if i >= max {
			b.WriteString(fmt.Sprintf("\n…另有 %d 个", len(as)-max))
			break
		}
		b.WriteString("- " + a.App)
		if a.Owner != "" {
			b.WriteString("（" + a.Owner + "）")
		}
		b.WriteString("\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

func feishuFooter(msg Message) string {
	switch msg.Kind {
	case KindEscalated:
		return "运维已确认需要研发介入；处置仍由运维牵头，" + time.Now().Format("01-02 15:04")
	case KindResolved:
		return "已恢复；如仍有异常，可能不是同一个根因 · " + time.Now().Format("01-02 15:04")
	case KindClosed:
		return "故障实例已收口（工单全部关闭或已拆空），可安排复盘 · " + time.Now().Format("01-02 15:04")
	case KindUpdate:
		return "只通知增量，不重复打扰 · " + time.Now().Format("01-02 15:04")
	case KindClaimRequest:
		// 必须说清"申请 ≠ 接手"。否则运维会以为这单已经归研发了，
		// 而实际上状态没变、升级倒计时还在跑。
		return "申请≠接手：状态未变、升级倒计时仍在跑，转不转由你定 · " + time.Now().Format("01-02 15:04")
	case KindQualityAlert:
		// 必须说清"这条不是给人处置的故障"。运维收到告警的第一反应是去
		// 找实例和工单；这条两者都没有，不说清就会白找一圈。
		return "这不是一次故障实例，没有工单可认领：要么安排人补齐标签，要么把阈值调上去 · " + time.Now().Format("01-02 15:04")
	case KindQualityRecover:
		return "指标已回到阈值以内；如仍与实际不符，检查是否样本不足未做判定 · " + time.Now().Format("01-02 15:04")
	case KindAnchorUp:
		// 必须说清"这不是故障结束了、也不算影响面扩大"：锚点升级只改
		// 这次故障的**性质与负责人**，处置状态、倒计时、ack 都没变。
		// 不说清的话，值班会以为收到了第三次告警（firing/update/这条）。
		return "故障性质已变化（根因层类别到了），原处置过程与倒计时不变；建议按新锚点重新定位 · " + time.Now().Format("01-02 15:04")
	case KindRemediationFailed:
		// 必须说清"平台不会自动重试"。不说的话值班会默认"它还会再试一次"
		// 而去做别的事 —— 那就变成了没人管的单。
		return "自愈动作未生效，线上未被改动；平台不会自动重试 · " + time.Now().Format("01-02 15:04")
	case KindRemediationRolledBack:
		// 两条都必须说：动作**已生效**（所以线上不是"没动过"），
		// 以及回滚**不会自动发生**（否则值班会等着平台自己回滚）。
		return "动作已生效但未恢复；平台不会自动回滚，需人工按说明处理 · " + time.Now().Format("01-02 15:04")
	case KindRemediationEscalated:
		// 说清"故障本身还没结束"：提级只改了级别与通知面，
		// 不改变"这件事还在发生"。
		return "自愈未解决问题，已提级并通知研发；故障本身仍未结束 · " + time.Now().Format("01-02 15:04")
	default:
		return "处置入口见按钮；同类告警已并入同一故障实例 · " + time.Now().Format("01-02 15:04")
	}
}

// FeishuCardJSON 返回卡片的 JSON 文本（美化缩进）。
// 给预览接口与调试用：可以直接粘到机器人调试工具里看效果。
func FeishuCardJSON(msg Message) string {
	body, err := json.MarshalIndent(feishuPayload(msg, "", 0), "", "  ")
	if err != nil {
		return "{}"
	}
	return string(body)
}
