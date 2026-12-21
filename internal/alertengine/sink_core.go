package alertengine

import (
	"context"
	"fmt"
	"strings"

	"github.com/haobinfei/ops-hub/internal/core/ticket"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// CoreSink 把引擎事件写进 core 的工单表。
//
// 与 portal 版的差别：那边复用 ticket.Service.Ingest（带团队 advisory lock），
// 这边靠 core_tickets 上「未关闭 + fingerprint」的唯一索引做并单，
// 并发下同样只会有一张单。
type CoreSink struct {
	Tickets *ticket.Store
	// Apps 可选：投递前补 catalog 身份（app-id/service/owner）。
	// nil 表示不富化，行为与不加时一致。
	Apps *AppEnricher
	// SeverityOf 按规则的 severity 字段取级别；为空时用 S3。
	SeverityOf func(rule Rule) string
}

func NewCoreSink(ts *ticket.Store) *CoreSink { return &CoreSink{Tickets: ts} }

func (s *CoreSink) Fire(ctx context.Context, ev Event) error {
	return s.send(ctx, ev, "firing")
}

func (s *CoreSink) Resolve(ctx context.Context, ev Event) error {
	return s.send(ctx, ev, "resolved")
}

func (s *CoreSink) send(ctx context.Context, ev Event, status string) error {
	// 先补 catalog 身份：85 条规则不可能都记得写 join，
	// 而且按 service 聚合的规则根本没有 pod 可 join。
	s.Apps.Enrich(ctx, ev.Labels)

	// 规则 YAML 上的 labels: —— 之前是**死字段**（解析进了 Rule.Labels，
	// 但构造 Event 时 Labels 用 s.Metric，全仓无人把 Rule.Labels 合并进来）。
	// ADR 0002 决定二把中间件身份标签的 C 渠道定为「规则声明」，
	// 所以这里合并：**已有标签不覆盖**（采集侧 relabel / 指标自带标签优先）。
	if ev.Labels != nil {
		for k, v := range ev.Rule.Labels {
			if k == "" || strings.TrimSpace(v) == "" {
				continue
			}
			if _, ok := ev.Labels[k]; !ok {
				ev.Labels[k] = v
			}
		}
	}

	// cluster 是 RCA 每条查询的过滤条件，不能靠「指标里刚好带了」。
	// 规则文件里写了的，落到标签上；已经有的不覆盖（外部标签优先）。
	if c := strings.TrimSpace(ev.Rule.Cluster); c != "" && ev.Labels != nil && ev.Labels["cluster"] == "" {
		ev.Labels["cluster"] = c
	}

	if ev.Rule.TeamName == "" {
		return fmt.Errorf("规则 %s 没写 team_name（团队名）", ev.Rule.ID)
	}

	// 级别优先取规则自己的 severity，再用回调覆盖（如果有）。
	//
	// 之前只靠回调，而 alertd 忘了接 —— 所有工单都落成默认的 S3，
	// 值班按级别排序时完全失真（规则写的是 S2）。
	// 现在直接从规则读，回调只是可选的覆盖点，忘记接也不会错。
	sev := strings.TrimSpace(ev.Rule.Severity)
	if s.SeverityOf != nil {
		if v := strings.TrimSpace(s.SeverityOf(ev.Rule)); v != "" {
			sev = v
		}
	}
	if sev == "" {
		sev = "S3" // 规则没写级别才用默认值
	}

	// 标题只放「规则名 · 对象」。
	//
	// 之前拿 annotations.summary 当标题，但有些规则的 summary 是一整段校准说明
	// （390~508 字，含换行），工单列表里直接变成一段文字墙。
	// summary 已经进了 description，不需要再当标题。
	title := strings.TrimSpace(ev.Rule.Name)
	if title == "" {
		title = ev.Rule.ID
	}
	if ev.Target != "" {
		title = fmt.Sprintf("%s · %s", title, ev.Target)
	}

	// rule_name 给人看，rule_id 给机器用 —— 之前只存了 ID，
	// 页面上全是 5f6a95f59e15 这种，值班人看不出是哪条规则。
	name := strings.TrimSpace(ev.Rule.Name)
	if name == "" {
		name = ev.Rule.ID
	}
	id, created, err := s.Tickets.Ingest(ctx, ticket.AlertEvent{
		Fingerprint: ticketFingerprint(ev),
		RuleName:    name,
		RuleID:      ev.Rule.ID,
		TeamName:    ev.Rule.TeamName,
		Status:      status,
		Severity:    sev,
		Title:       title,
		Description: describe(ev),
		Target:      ev.Target,
		Value:       ev.Value,
		Labels:      ev.Labels,
		At:          ev.At,
		RuleFor:     ev.Rule.For,
		RuleNote:    strings.TrimSpace(ev.Rule.Annotations["summary"]),
	})
	if err != nil {
		return err
	}
	if created {
		logx.Infof("建单 %s（rule=%s group=%s）", id, ev.Rule.ID, ev.Rule.TeamName)
	}
	return nil
}

// ticketFingerprint 是工单去重用的键。
//
// 必须带规则 ID：Fingerprint(ev) 只由标签算出，两条不同的规则命中同一个对象时
// 标签完全相同 → 指纹相同 → 后到的规则会更新前者的工单，两个告警合成一张单。
// 2026-11-30 实测：`serving 单副本流量倾斜` 与 `容器 CPU 被节流` 都用
// {namespace=serving, service=order}，共用指纹 54a5180e，工单被串了。
//
// 引擎的 for 状态本来就按 (ruleID, fingerprint) 存，这里只是把同样的隔离
// 带到工单层。
func ticketFingerprint(ev Event) string {
	return ev.Rule.ID + "/" + ev.Fingerprint
}

// describe 生成工单描述：把触发条件、当前值和标签写清楚，
// 值班人打开单子就知道「哪条规则、现在多少、命中哪个对象」。
// describe 生成工单描述。
//
// 只说三件事：看什么指标、作用在谁身上、现在多少。
// 之前塞了规则 summary（有些是整段校准说明）、完整标签集，值班的人
// 打开工单要先翻过一堆背景才能看到"到底哪个指标不对劲"。
// 完整的标签仍在 alert_labels（jsonb）里，需要时查数据库或告警页展开。
func describe(ev Event) string {
	var b strings.Builder
	fmt.Fprintf(&b, "监控表达式：\n%s\n", strings.TrimSpace(ev.Rule.Expr))
	if ev.Target != "" {
		fmt.Fprintf(&b, "对象：%s\n", ev.Target)
	}
	fmt.Fprintf(&b, "当前值：%.2f\n", ev.Value)
	return b.String()
}
