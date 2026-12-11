package faulttree

// 分支配置校验的行为测试（US-601）。
//
// 这一组测的是**判据本身**，不是"接线在不在"（那是 core 包的契约测试）。
// 之所以要行为断言：契约测试只能证明 ValidateBranch 被调用了，
// 证明不了它判得对 —— 把 ParseBranch 的调用换成 `return b, nil`
// 照样满足"调用了 ParseBranch"之外的所有源码断言。

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestValidateBranch(t *testing.T) {
	cases := []struct {
		name    string
		in      Branch
		wantErr string // 期望错误里包含的子串（空 = 期望通过）
	}{
		{
			name: "正常：一条 patterns 条件",
			in: Branch{
				ID: "db", FaultClass: "dependency",
				Conditions: json.RawMessage(`{"all":[{"patterns":["*PG*"]}]}`),
			},
		},
		{
			name:    "id 为空",
			in:      Branch{FaultClass: "dependency", Conditions: json.RawMessage(`{"all":[{"rule":"x"}]}`)},
			wantErr: "分支 id 必填",
		},
		{
			name:    "类别为空",
			in:      Branch{ID: "db", Conditions: json.RawMessage(`{"all":[{"rule":"x"}]}`)},
			wantErr: "必须指定所属类别",
		},
		{
			// 这是最关键的一例：无条件分支会吞掉所有故障（它是"永远命中"的），
			// 而页面上它看起来就是一条普普通通的分支。
			name:    "无条件（空 all）",
			in:      Branch{ID: "db", FaultClass: "dependency", Conditions: json.RawMessage(`{"all":[]}`)},
			wantErr: "没有任何条件",
		},
		{
			name:    "条件为完全空的 JSON",
			in:      Branch{ID: "db", FaultClass: "dependency", Conditions: json.RawMessage(`{}`)},
			wantErr: "没有任何条件",
		},
		{
			// 指标条件缺阈值 = 恒成立（v > nil 之类无从比较），必须拒。
			name: "指标条件缺阈值",
			in: Branch{ID: "db", FaultClass: "dependency",
				Conditions: json.RawMessage(`{"all":[{"metric":"pg_up"}]}`)},
			wantErr: "缺 gt/lt 阈值",
		},
		{
			name: "指标条件带阈值",
			in: Branch{ID: "db", FaultClass: "dependency",
				Conditions: json.RawMessage(`{"all":[{"metric":"pg_up","lt":1}]}`)},
		},
		{
			name:    "条件 JSON 语法错",
			in:      Branch{ID: "db", FaultClass: "dependency", Conditions: json.RawMessage(`{"all": [`)},
			wantErr: "不是合法 JSON",
		},
		{
			name: "单个条件为空对象",
			in: Branch{ID: "db", FaultClass: "dependency",
				Conditions: json.RawMessage(`{"all":[{}]}`)},
			wantErr: "条件为空",
		},
		{
			// conditions 为 nil 时不应 panic，应报"没有任何条件"。
			name:    "conditions 为 nil",
			in:      Branch{ID: "db", FaultClass: "dependency"},
			wantErr: "没有任何条件",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := ValidateBranch(c.in)
			if c.wantErr == "" {
				if err != nil {
					t.Fatalf("期望通过，得到错误：%v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("期望报错（含 %q），但通过了 —— "+
					"这条配置进了库就会「保存成功、永远不命中」", c.wantErr)
			}
			if !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("错误信息应含 %q，得到 %q", c.wantErr, err.Error())
			}
		})
	}
}

// TestValidateBranchLiftsRunbookFromConditions 断言条件里的 runbook 会被提到列上。
//
// 求值时列优先（Evaluate 里 `if res.Runbook == "" { res.Runbook = b.Runbook }`
// 的顺序说明列先被读），两处都能写是历史原因。不提取的话，
// "页面上填在条件里的那份"与"实际下发的那份"可能不是一个 ——
// 而配置页只让用户填一处，另一处对他就等于不存在。
func TestValidateBranchLiftsRunbookFromConditions(t *testing.T) {
	got, err := ValidateBranch(Branch{
		ID: "db", FaultClass: "dependency",
		Conditions: json.RawMessage(`{"all":[{"rule":"x"}],"runbook":"先看连接数"}`),
	})
	if err != nil {
		t.Fatalf("不应报错：%v", err)
	}
	if got.Runbook != "先看连接数" {
		t.Errorf("条件里的 runbook 应被提到列上，得到 %q", got.Runbook)
	}
	// 列上已有值时不被条件覆盖（列是显式填写的那一处）。
	got2, err := ValidateBranch(Branch{
		ID: "db", FaultClass: "dependency", Runbook: "列上的",
		Conditions: json.RawMessage(`{"all":[{"rule":"x"}],"runbook":"条件里的"}`),
	})
	if err != nil {
		t.Fatalf("不应报错：%v", err)
	}
	if got2.Runbook != "列上的" {
		t.Errorf("列上已有 runbook 时不应被条件里那份覆盖，得到 %q", got2.Runbook)
	}
}
