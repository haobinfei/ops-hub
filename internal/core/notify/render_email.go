package notify

// 邮件模板（HTML）。
//
// 邮件的读者与 IM 不同：点开邮件的人往往是隔了几小时来复盘，或者没在看 IM。
// 所以邮件要**自包含** —— 不带按钮依赖（邮件客户端会拦），关键信息全部内联，
// 并且用纯 HTML 表格布局（不用 flex，Outlook 会崩）。
//
// 配色按严重度走同一条口径（与飞书卡片一致），但邮件客户端对 CSS 支持有限，
// 所以用内联 style，不放 <style> 块。

import (
	"fmt"
	"html"
	"strings"
	"time"
)

// renderEmailHTML 产出一封自包含的 HTML 邮件。
func renderEmailHTML(msg Message) string {
	accent := emailAccent(msg)
	var b strings.Builder

	b.WriteString(`<!DOCTYPE html><html><head><meta charset="UTF-8"></head><body style="margin:0;padding:0;background:#f5f5f4;">`)
	b.WriteString(`<table role="presentation" width="100%" cellpadding="0" cellspacing="0" style="background:#f5f5f4;padding:24px 12px;"><tr><td align="center">`)
	b.WriteString(`<table role="presentation" width="600" cellpadding="0" cellspacing="0" style="max-width:600px;background:#ffffff;border:1px solid #e5e5e4;border-radius:8px;overflow:hidden;font-family:-apple-system,BlinkMacSystemFont,'Segoe UI','PingFang SC','Microsoft YaHei',sans-serif;">`)

	// 头部色条 + 标题：色条是"一眼看严重度"的唯一手段
	fmt.Fprintf(&b, `<tr><td style="height:4px;background:%s;line-height:4px;font-size:0;">&nbsp;</td></tr>`, accent)
	b.WriteString(`<tr><td style="padding:20px 24px 8px;">`)
	fmt.Fprintf(&b, `<div style="font-size:12px;color:#888780;letter-spacing:.5px;">%s</div>`, html.EscapeString(emailKicker(msg)))
	fmt.Fprintf(&b, `<div style="font-size:18px;font-weight:600;color:#2c2c2a;margin-top:6px;line-height:1.4;">%s</div>`, html.EscapeString(msg.Title))
	b.WriteString(`</td></tr>`)

	// 关键字段表
	b.WriteString(`<tr><td style="padding:8px 24px 0;"><table role="presentation" width="100%" cellpadding="0" cellspacing="0">`)
	rows := [][2]string{}
	if msg.Category != "" {
		rows = append(rows, [2]string{"故障类别", msg.Category})
	}
	if msg.Severity != "" {
		rows = append(rows, [2]string{"严重度", msg.Severity})
	}
	if !msg.At.IsZero() {
		rows = append(rows, [2]string{"发生时间", msg.At.Format("2006-01-02 15:04:05")})
	}
	if msg.RootID != "" {
		// 这一行的标签必须跟着 kind 走。原来一律写"故障实例"，
		// 结果申请接手邮件里显示「故障实例 t-1」（其实是工单号）、
		// 数据质量邮件里显示「故障实例 missing_dim_rate」（其实是指标名）——
		// 邮件是隔几小时复盘时才看的，标签错了就会把人引到错误的表里去查。
		rows = append(rows, [2]string{rootIDLabel(msg.Kind), msg.RootID})
	}
	for _, r := range rows {
		b.WriteString(`<tr>`)
		fmt.Fprintf(&b, `<td width="88" style="padding:6px 12px 6px 0;font-size:13px;color:#888780;vertical-align:top;">%s</td>`, html.EscapeString(r[0]))
		fmt.Fprintf(&b, `<td style="padding:6px 0;font-size:13px;color:#2c2c2a;vertical-align:top;word-break:break-all;">%s</td>`, html.EscapeString(r[1]))
		b.WriteString(`</tr>`)
	}
	b.WriteString(`</table></td></tr>`)

	// 正文
	if msg.Body != "" {
		b.WriteString(`<tr><td style="padding:14px 24px 0;">`)
		fmt.Fprintf(&b, `<div style="font-size:14px;line-height:1.7;color:#2c2c2a;">%s</div>`, html.EscapeString(msg.Body))
		b.WriteString(`</td></tr>`)
	}

	// Note 是"这次事件说明了什么变化"（如锚点升级的"由 X 升为 Y"）。
	// 单独一块、加粗，与飞书卡片同一处理：它是这条通知唯一的重点。
	if msg.Note != "" {
		b.WriteString(`<tr><td style="padding:10px 24px 0;">`)
		fmt.Fprintf(&b, `<div style="font-size:14px;font-weight:600;line-height:1.7;color:%s;">%s</div>`, emailAccent(msg), html.EscapeString(msg.Note))
		b.WriteString(`</td></tr>`)
	}

	// 受影响清单
	list := msg.Affected
	if msg.Kind == KindUpdate && len(msg.NewAff) > 0 {
		list = msg.NewAff
	}
	if len(list) > 0 {
		title := fmt.Sprintf("受影响应用（%d）", len(list))
		if msg.Kind == KindUpdate {
			title = "本次新增受影响"
		}
		b.WriteString(`<tr><td style="padding:16px 24px 0;">`)
		fmt.Fprintf(&b, `<div style="font-size:13px;font-weight:600;color:#5f5e5a;margin-bottom:8px;">%s</div>`, html.EscapeString(title))
		b.WriteString(`<table role="presentation" width="100%" cellpadding="0" cellspacing="0" style="border-collapse:collapse;">`)
		max := 30
		for i, a := range list {
			if i >= max {
				fmt.Fprintf(&b, `<tr><td colspan="2" style="padding:6px 0;font-size:13px;color:#888780;">…另有 %d 个</td></tr>`, len(list)-max)
				break
			}
			b.WriteString(`<tr>`)
			fmt.Fprintf(&b, `<td style="padding:5px 8px;font-size:13px;color:#2c2c2a;border-bottom:1px solid #f1efe8;">%s</td>`, html.EscapeString(a.App))
			fmt.Fprintf(&b, `<td style="padding:5px 8px;font-size:12px;color:#888780;border-bottom:1px solid #f1efe8;text-align:right;">%s</td>`, html.EscapeString(a.Owner))
			b.WriteString(`</tr>`)
		}
		b.WriteString(`</table></td></tr>`)
	}

	// 底部提示
	b.WriteString(`<tr><td style="padding:18px 24px 22px;">`)
	fmt.Fprintf(&b, `<div style="font-size:12px;color:#888780;line-height:1.7;border-top:1px solid #f1efe8;padding-top:12px;">%s</div>`, html.EscapeString(emailFooter(msg)))
	b.WriteString(`</td></tr>`)

	b.WriteString(`</table></td></tr></table></body></html>`)
	return b.String()
}

// emailAccent 与飞书卡片同一口径，只是换成十六进制色值。
func emailAccent(msg Message) string {
	switch msg.Kind {
	case KindResolved, KindQualityRecover, KindClosed:
		return "#1d9e75" // green
	case KindEscalated, KindQualityAlert, KindAnchorUp:
		// 橙/琥珀：要人动，但不是"系统在烧"（与飞书 feishuColor 同一条口径）。
		// 锚点升级在内。
		return "#d85a30" // orange
	case KindUpdate:
		return "#ba7517" // amber
	case KindClaimRequest:
		return "#378add" // blue，同飞书：请求不是火警
	case KindRemediationFailed:
		return "#d85a30" // orange，同飞书：动作没生效，线上未被改动
	case KindRemediationRolledBack, KindRemediationEscalated:
		// 红：线上被动过且没变好 / 已提级 S1。与 failed 同色的话，
		// 邮件列表里两条长得一样 —— 而它们的处置动作完全不同。
		return "#e24b4a"
	}
	switch msg.Severity {
	case "S1", "S2":
		return "#e24b4a" // red
	case "S3":
		return "#ba7517" // amber
	default:
		return "#378add" // blue
	}
}

func emailKicker(msg Message) string {
	switch msg.Kind {
	case KindFiring:
		return "告警通知"
	case KindUpdate:
		return "影响面更新"
	case KindEscalated:
		return "升级 · 需要研发介入"
	case KindResolved:
		return "恢复通知"
	case KindClosed:
		return "收口通知 · 可复盘"
	case KindClaimRequest:
		return "申请接手"
	case KindQualityAlert:
		return "数据质量告警 · 非故障实例"
	case KindQualityRecover:
		return "数据质量恢复"
	case KindAnchorUp:
		// 与飞书同一句：这不是新故障、也不是影响扩大，是故障性质变了。
		return "锚点升级 · 故障性质变化"
	case KindRemediationFailed:
		return "自愈未完成 · 动作未生效"
	case KindRemediationRolledBack:
		return "自愈未恢复 · 需要人工回滚"
	case KindRemediationEscalated:
		return "自愈失败 · 已提级 S1"
	}
	// 落到这里说明新加了 kind 没登记 —— 用 kind 本值兜住，别静默成"通知"
	// （TestEveryKindHasTitle 钉住所有已登记的 kind）。
	if s := string(msg.Kind); s != "" {
		return s
	}
	return "通知"
}

func emailFooter(msg Message) string {
	switch msg.Kind {
	case KindEscalated:
		return fmt.Sprintf("运维已确认需要研发介入，处置仍由运维牵头。本邮件由运维平台自动发出 · %s", time.Now().Format("2006-01-02 15:04"))
	case KindResolved:
		return fmt.Sprintf("故障已恢复，受影响应用应随之恢复；如仍有异常，可能不是同一个根因。本邮件由运维平台自动发出 · %s", time.Now().Format("2006-01-02 15:04"))
	case KindClosed:
		return "本次故障实例已收口（工单全部关闭或已拆空），可安排复盘。本邮件由运维平台自动发出 · " + time.Now().Format("2006-01-02 15:04")
	case KindUpdate:
		return "只通知增量，同一故障不会重复打扰。本邮件由运维平台自动发出 · " + time.Now().Format("2006-01-02 15:04")
	case KindClaimRequest:
		return "申请≠接手：工单状态未变、升级倒计时仍在跑，转不转由值班决定。本邮件由运维平台自动发出 · " + time.Now().Format("2006-01-02 15:04")
	case KindQualityAlert:
		return "这不是一次故障实例，没有可认领的工单：需要安排人补齐标签，或者把阈值调到与实际相符。本邮件由运维平台自动发出 · " + time.Now().Format("2006-01-02 15:04")
	case KindQualityRecover:
		return "指标已回到阈值以内。若与实际不符，请确认这一轮样本是否够——样本不足时不做判定，也不该被当成已恢复。本邮件由运维平台自动发出 · " + time.Now().Format("2006-01-02 15:04")
	case KindAnchorUp:
		return "锚点只上移不回落：如果根因告警恢复了而症状仍在，会标待人工复核，不会自动降级（US-104）。本邮件由运维平台自动发出 · " + time.Now().Format("2006-01-02 15:04")
	case KindRemediationFailed:
		// 邮件是隔几小时复盘时才看的，所以这里必须写明"线上处于什么状态"
		// 与"接下来谁来做"。只写"自愈失败"的话，读邮件的人无从判断
		// 该不该现在动手。
		return "自愈动作未生效，线上系统未被改动，故障本身仍未解决。平台不会自动重试：可在工单上重新批准该提案，或重新触发分析。本邮件由运维平台自动发出 · " + time.Now().Format("2006-01-02 15:04")
	case KindRemediationRolledBack:
		return "自愈动作已生效，但验收判定未恢复。平台不会自动回滚（回滚同样改线上系统），需人工按工单上的回滚说明处理。本邮件由运维平台自动发出 · " + time.Now().Format("2006-01-02 15:04")
	case KindRemediationEscalated:
		return "自愈未能解决问题，已提级为 S1 并通知研发；故障本身仍在发生。处置仍由运维牵头，研发介入分析根因。本邮件由运维平台自动发出 · " + time.Now().Format("2006-01-02 15:04")
	default:
		return "同类告警已并入同一故障实例，处置入口见平台。本邮件由运维平台自动发出 · " + time.Now().Format("2006-01-02 15:04")
	}
}

// rootIDLabel 是邮件里 RootID 那一栏该叫什么。
//
// 三种情况的目标是不同的表：实例 id / 工单号 / 指标名。一律写"故障实例"
// 会把人引到错误的表里去查 —— 邮件恰恰是隔几小时复盘时才看的，
// 那时候没人会回头怀疑这一栏的标签。
func rootIDLabel(k Kind) string {
	switch k {
	case KindClaimRequest:
		return "工单"
	case KindQualityAlert, KindQualityRecover:
		return "指标"
	}
	return "故障实例"
}

// EmailPreviewHTML 返回渲染好的邮件 HTML（不含 MIME 包装），
// 可直接在浏览器里打开预览。
func EmailPreviewHTML(msg Message) string { return renderEmailHTML(msg) }
