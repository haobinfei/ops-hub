package core

// restartAlertOf 的单元测试。
//
// 为什么必须有单测、而不是靠 restart_contract_test.go 里那句"调用了它"：
// 那个断言只能证明它被调用，证明不了它**认对了告警**。注入验证时确认过：
// 把函数体换成"返回第一条告警"，源码断言依然全绿（函数名还在、调用还在），
// 而实际行为是——建单那条不是重启类、后并入的才是重启类时，整块重启汇总
// 用错误告警的指纹去统计，数出的是另一条告警的次数。
// 判定类的纯函数必须用行为断言钉住。

import (
	"testing"

	"github.com/haobinfei/ops-hub/internal/core/ticket"
)

func TestRestartAlertOf(t *testing.T) {
	cases := []struct {
		name            string
		alerts          []ticket.TicketAlert
		wantFingerprint string
		wantRule        string
	}{
		{
			name: "第一条就是重启类",
			alerts: []ticket.TicketAlert{
				{Fingerprint: "fp-restart", RuleName: "Pod 重启次数异常"},
				{Fingerprint: "fp-other", RuleName: "serving 5xx 升高"},
			},
			wantFingerprint: "fp-restart",
			wantRule:        "Pod 重启次数异常",
		},
		{
			// 这是最关键的一例：建单那条不是重启类，后并入的才是。
			// 只看第一条（或用单上的 rule_name）会整块漏掉重启汇总。
			name: "重启类排在后面",
			alerts: []ticket.TicketAlert{
				{Fingerprint: "fp-other", RuleName: "serving 5xx 升高"},
				{Fingerprint: "fp-oom", RuleName: "容器 OOMKilled 连续"},
			},
			wantFingerprint: "fp-oom",
			wantRule:        "容器 OOMKilled 连续",
		},
		{
			// 返回的指纹必须是**命中那条**的。用别的告警的指纹去数，
			// 数出来的是另一条告警的重启次数。
			name: "多条重启类时取第一条命中的（指纹要配对）",
			alerts: []ticket.TicketAlert{
				{Fingerprint: "fp-a", RuleName: "Pod 重启次数异常"},
				{Fingerprint: "fp-b", RuleName: "OOM 重启"},
			},
			wantFingerprint: "fp-a",
			wantRule:        "Pod 重启次数异常",
		},
		{
			name: "没有重启类",
			alerts: []ticket.TicketAlert{
				{Fingerprint: "fp-other", RuleName: "serving 5xx 升高"},
				{Fingerprint: "fp-db", RuleName: "PostgreSQL 连接打满"},
			},
			wantFingerprint: "",
			wantRule:        "",
		},
		{
			name:            "没有关联告警",
			alerts:          nil,
			wantFingerprint: "",
			wantRule:        "",
		},
	}
	for _, c := range cases {
		fp, rule := restartAlertOf(c.alerts)
		if fp != c.wantFingerprint || rule != c.wantRule {
			t.Errorf("%s: 期望 (%q,%q)，得到 (%q,%q)\n"+
				"指纹与规则名必须配同一对：用 A 的指纹配 B 的规则会数错告警的重启次数",
				c.name, c.wantFingerprint, c.wantRule, fp, rule)
		}
	}
}
