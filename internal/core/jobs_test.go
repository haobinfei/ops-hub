package core

import (
	"encoding/json"
	"strings"
	"testing"
)

// 审批强度只能来自模板。如果这里能被调用方覆盖，「高风险必须双人」就形同虚设。
func TestApproveMode(t *testing.T) {
	cases := []struct {
		raw      string
		wantMode string
		wantN    int
	}{
		{`{"mode":"none"}`, "none", 1},
		{`{"mode":"single"}`, "single", 1},
		{`{"mode":"dual"}`, "dual", 2},
		{`{}`, "none", 1}, // 没声明 = 不需要审批
		// 拼错不能回落成 none（那等于静默关掉审批），要往严的方向落
		{`{"mode":"singel"}`, "single", 1},
		{``, "none", 1},
	}
	for _, c := range cases {
		m, n := approveMode(json.RawMessage(c.raw))
		if m != c.wantMode || n != c.wantN {
			t.Errorf("approveMode(%s) = (%s,%d), want (%s,%d)", c.raw, m, n, c.wantMode, c.wantN)
		}
	}
}

func TestMergeParams(t *testing.T) {
	schema := []ParamSpec{
		{K: "prefix", Label: "前缀", Required: true},
		{K: "dry", Label: "试运行", Default: "yes"},
	}

	if _, err := mergeParams(schema, map[string]string{}); err == nil {
		t.Fatal("缺必填项应该报错")
	} else if !strings.Contains(err.Error(), "前缀") {
		t.Fatalf("报错应点名是哪个字段：%v", err)
	}

	got, err := mergeParams(schema, map[string]string{"prefix": "session:"})
	if err != nil {
		t.Fatal(err)
	}
	if got["prefix"] != "session:" || got["dry"] != "yes" {
		t.Fatalf("默认值没填上：%v", got)
	}

	// 未知参数必须报错：模板改了参数名、前端还在提交旧名字时，
	// 静默忽略会变成「作业跑了但用的不是你以为的参数」。
	if _, err := mergeParams(schema, map[string]string{"prefix": "x", "old_name": "y"}); err == nil {
		t.Fatal("未知参数应该报错")
	}
}

func TestImpactText(t *testing.T) {
	tpl := &JobTemplate{Title: "清 Redis 缓存"}

	plain := impactText(tpl, []string{"redis-0", "redis-1"}, false)
	if !strings.Contains(plain, "执行") || !strings.Contains(plain, "2 台") {
		t.Fatalf("影响面应写清动作与台数：%s", plain)
	}

	dry := impactText(tpl, []string{"redis-0"}, true)
	if !strings.Contains(dry, "不改动任何东西") {
		t.Fatalf("dry-run 必须明确说不会改动：%s", dry)
	}

	// 台数多的时候要截断，否则审批单上的影响面会变成一长串主机名
	many := make([]string, 9)
	for i := range many {
		many[i] = "host-00" + string(rune('0'+i))
	}
	long := impactText(tpl, many, false)
	if !strings.Contains(long, "等 9 台") {
		t.Fatalf("超过 6 台应折叠：%s", long)
	}
}
