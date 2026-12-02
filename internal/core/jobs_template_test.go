package core

import (
	"strings"
	"testing"
)

// 这组用例守的是同一件事：**模板声明必须和它实际做的事一致**。
// 只要「低风险 + 免审批」的模板里出现改系统的动作，就必须拦下来。
func TestLooksMutating(t *testing.T) {
	cases := []struct {
		script string
		want   string // 命中标记，空表示只读
	}{
		// 只读
		{"df -hT", ""},
		{`journalctl -u "$OPSHUB_UNIT" -n 50 --no-pager 2>&1 || true`, ""},
		{`systemctl is-active "$OPSHUB_UNIT"`, ""},
		{`a=$(systemctl is-enabled x 2>&1 || true); echo "$a"`, ""},
		{"ps -eo pid,pcpu,comm --sort=-pcpu | head -11", ""},
		{"curl -fsSL https://example.com/health", ""},
		{"free -m; echo; swapon --show", ""},

		// 改系统
		{"systemctl restart nginx", "systemctl restart"},
		{"rm -f /tmp/x", "rm"},
		{"echo hi > /tmp/x", ">"},
		{"sed -i 's/a/b/' /etc/x.conf", "sed -i"},
		{"curl -o /tmp/a http://x", "curl -o"},
		{"apt-get install -y htop", "apt-get"},
	}
	for _, c := range cases {
		got := looksMutating(c.script)
		if got != c.want {
			t.Errorf("looksMutating(%q) = %q, want %q", c.script, got, c.want)
		}
	}
}

func TestValidateTemplateApprovalMustMatchRisk(t *testing.T) {
	base := func(script, risk, mode string) *templateReq {
		return &templateReq{Name: "t1", Title: "测试", Executor: "shell",
			Script: script, Risk: risk, ApproveMode: mode}
	}

	// 只读 + 免审批：放行
	if _, err := validateTemplate(base("df -hT", "low", "none")); err != nil {
		t.Fatalf("只读脚本应允许免审批：%v", err)
	}

	// 会改系统 + 免审批：必须拒。这是最常见的「顺手标成 low」事故起点。
	if _, err := validateTemplate(base("rm -f /tmp/x", "low", "none")); err == nil {
		t.Fatal("会改系统的脚本不能免审批")
	} else if !strings.Contains(err.Error(), "改变系统") {
		t.Fatalf("报错要说清原因：%v", err)
	}

	// 会改系统 + 中风险 + 一人审批：放行
	if _, err := validateTemplate(base("systemctl restart nginx", "mid", "single")); err != nil {
		t.Fatalf("中风险+审批应放行：%v", err)
	}

	// 中风险 + 免审批：拒（风险等级与审批强度必须匹配）
	if _, err := validateTemplate(base("systemctl restart nginx", "mid", "none")); err == nil {
		t.Fatal("中风险模板不能免审批")
	}

	// 高风险 + 单人：拒
	if _, err := validateTemplate(base("systemctl restart nginx", "high", "single")); err == nil {
		t.Fatal("高风险模板必须双人审批")
	}
}

func TestValidateTemplateFields(t *testing.T) {
	ok := &templateReq{Name: "disk.df2", Title: "磁盘", Executor: "shell", Script: "df -h"}
	if _, err := validateTemplate(ok); err != nil {
		t.Fatalf("合法模板被拒：%v", err)
	}

	bad := []struct {
		name string
		req  *templateReq
		want string
	}{
		{"大写标识", &templateReq{Name: "Disk", Title: "x", Executor: "shell", Script: "df"}, "模板标识"},
		{"缺标题", &templateReq{Name: "abc", Executor: "shell", Script: "df"}, "标题"},
		{"空脚本", &templateReq{Name: "abc", Title: "x", Executor: "shell", Script: "  "}, "脚本不能为空"},
		{"未知执行器", &templateReq{Name: "abc", Title: "x", Executor: "ansible"}, "executor"},
		{"未知模块", &templateReq{Name: "abc", Title: "x", Executor: "module", Module: "nope"}, "不认识模块"},
		{"坏参数名", &templateReq{Name: "abc", Title: "x", Executor: "shell", Script: "df",
			Params: []ParamSpec{{K: "Bad-Key"}}}, "参数名"},
	}
	for _, c := range bad {
		if _, err := validateTemplate(c.req); err == nil {
			t.Errorf("%s：应该被拒", c.name)
		} else if !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s：报错应包含 %q，实际 %v", c.name, c.want, err)
		}
	}

	// 参数名重复
	dup := &templateReq{Name: "abc", Title: "x", Executor: "shell", Script: "df",
		Params: []ParamSpec{{K: "unit"}, {K: "unit"}}}
	if _, err := validateTemplate(dup); err == nil {
		t.Error("参数名重复应被拒")
	}
}
