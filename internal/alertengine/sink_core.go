package alertengine

import (
	"context"
	"fmt"
	"log"
	"strings"

	"github.com/haobinfei/ops-hub/internal/core/ticket"
)

// CoreSink 把引擎事件写进 core 的工单表。
//
// 与 portal 版的差别：那边复用 ticket.Service.Ingest（带业务组 advisory lock），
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

	if ev.Rule.BusiGroup == "" {
		return fmt.Errorf("规则 %s 没写 busi_group", ev.Rule.ID)
	}

	sev := "S3"
	if s.SeverityOf != nil {
		if v := s.SeverityOf(ev.Rule); v != "" {
			sev = v
		}
	}

	title := strings.TrimSpace(ev.Rule.Annotations["summary"])
	if title == "" {
		title = ev.Rule.Name
	}
	if ev.Target != "" {
		title = fmt.Sprintf("%s · %s", title, ev.Target)
	}

	id, created, err := s.Tickets.Ingest(ctx, ticket.AlertEvent{
		Fingerprint: ev.Fingerprint,
		RuleName:    ev.Rule.ID,
		BusiGroup:   ev.Rule.BusiGroup,
		Status:      status,
		Severity:    sev,
		Title:       title,
		Description: describe(ev),
		Target:      ev.Target,
		Value:       ev.Value,
		Labels:      ev.Labels,
		At:          ev.At,
	})
	if err != nil {
		return err
	}
	if created {
		log.Printf("建单 %s（rule=%s group=%s）", id, ev.Rule.ID, ev.Rule.BusiGroup)
	}
	return nil
}

// describe 生成工单描述：把触发条件、当前值和标签写清楚，
// 值班人打开单子就知道「哪条规则、现在多少、命中哪个对象」。
func describe(ev Event) string {
	var b strings.Builder
	fmt.Fprintf(&b, "规则：%s\n", ev.Rule.ID)
	if s := ev.Rule.Annotations["summary"]; s != "" {
		fmt.Fprintf(&b, "说明：%s\n", s)
	}
	fmt.Fprintf(&b, "表达式：%s\n", ev.Rule.Expr)
	fmt.Fprintf(&b, "触发值：%.2f\n", ev.Value)
	if ev.Target != "" {
		fmt.Fprintf(&b, "对象：%s\n", ev.Target)
	}
	if len(ev.Labels) > 0 {
		pairs := make([]string, 0, len(ev.Labels))
		for k, v := range ev.Labels {
			pairs = append(pairs, k+"="+v)
		}
		fmt.Fprintf(&b, "标签：%s\n", strings.Join(pairs, " "))
	}
	return b.String()
}
