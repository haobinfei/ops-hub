package rca

// 排查手册配置校验的行为测试（US-602）。
//
// 重点在**静默失效**的三个方向：
//
//	依赖组件写了个运行时不认识的 key  → 那一项被 continue 跳过，手册不加载
//	匹配模式正则写错                  → matchPlaybooks logx.Error 后返回 nil
//	正文为空                          → 加载进 prompt 却什么都没说

import (
	"strings"
	"testing"
)

func TestValidatePlaybook(t *testing.T) {
	base := func() PlaybookRow {
		return PlaybookRow{
			Name:         "Redis 集群失联",
			MatchPattern: "Redis|redis",
			Body:         "先看 cluster_state 与主从复制延迟。",
			Priority:     100,
		}
	}
	cases := []struct {
		name    string
		mutate  func(*PlaybookRow)
		wantErr string
	}{
		{name: "正常", mutate: func(*PlaybookRow) {}},
		{
			name:    "名称为空",
			mutate:  func(p *PlaybookRow) { p.Name = "  " },
			wantErr: "手册名必填",
		},
		{
			name:    "正文为空",
			mutate:  func(p *PlaybookRow) { p.Body = "   " },
			wantErr: "正文不能为空",
		},
		{
			// 空模式是合法的：它表示"不自动匹配，只靠别的册子 depends_on 引进来"。
			name:   "空匹配模式（只靠依赖补齐引入）",
			mutate: func(p *PlaybookRow) { p.MatchPattern = "" },
		},
		{
			// 最常见的笔误：把正则写成 glob。
			name:    "匹配模式写成 glob",
			mutate:  func(p *PlaybookRow) { p.MatchPattern = "*Redis*" },
			wantErr: "不是合法正则",
		},
		{
			name:    "匹配模式括号未闭合",
			mutate:  func(p *PlaybookRow) { p.MatchPattern = "(Redis" },
			wantErr: "不是合法正则",
		},
		{
			name:    "依赖了不支持的组件",
			mutate:  func(p *PlaybookRow) { p.DependsOn = "mysql" },
			wantErr: "不被支持",
		},
		{
			// 关键：支持的组件必须放行 —— 否则这条校验会误伤正常配置。
			name:   "依赖 redis（支持）",
			mutate: func(p *PlaybookRow) { p.DependsOn = "redis" },
		},
		{
			// 大小写与空格必须归一化：读路径对 depends_on 做 ToLower+TrimSpace，
			// 写入侧不规范的话，"Redis"能被读路径匹配、却会被这里的校验拒。
			name:   "依赖 REDIS（大写应归一化后放行）",
			mutate: func(p *PlaybookRow) { p.DependsOn = " REDIS " },
		},
		{
			name:    "依赖里混了不支持的（部分非法也整条拒）",
			mutate:  func(p *PlaybookRow) { p.DependsOn = "redis,mysql" },
			wantErr: "不被支持",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := base()
			c.mutate(&p)
			_, err := ValidatePlaybook(p)
			if c.wantErr == "" {
				if err != nil {
					t.Fatalf("期望通过，得到错误：%v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("期望报错（含 %q），但通过了", c.wantErr)
			}
			if !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("错误信息应含 %q，得到 %q", c.wantErr, err.Error())
			}
		})
	}
}

// TestValidatePlaybookNormalizesDependsOn 断言落库前 depends_on 被规整成
// 与读路径同样的形态（小写、无空格、去重、有序）。
//
// 不规整的后果是"同一个依赖被存成两个值"：`Redis` 与 `redis` 都是合法输入，
// 库里两行看着都对，而 dependencyComponents（读路径）归一到小写后
// 其中一个能匹配、另一个匹配不上 —— 表现为"某本手册的依赖有时补有时不补"。
func TestValidatePlaybookNormalizesDependsOn(t *testing.T) {
	got, err := ValidatePlaybook(PlaybookRow{
		Name: "x", Body: "y",
		DependsOn: " Postgres , redis ,POSTGRES, ",
	})
	if err != nil {
		t.Fatalf("不应报错：%v", err)
	}
	if got.DependsOn != "postgres,redis" {
		t.Errorf("depends_on 应被规整为 `postgres,redis`（小写/去空格/去重/有序），得到 %q", got.DependsOn)
	}
}

// TestUnsupportedComponentsMatchesRuntimeKeywords 钉住"校验清单 == 运行时清单"。
//
// 这是本文件最重要的一条：校验用一份手抄的清单时，
// 后端给 componentKeywords 加了新组件、校验仍然按旧的拒绝（合法配置被拒），
// 或者反过来 —— 校验放行了，dependencyPlaybooks 里 `if !ok { continue }` 静默跳过。
// 两个方向都不报错。这里直接拿 componentKeywords 的键集当期望值。
func TestUnsupportedComponentsMatchesRuntimeKeywords(t *testing.T) {
	supported := SupportedComponents()
	if len(supported) != len(componentKeywords) {
		t.Fatalf("SupportedComponents 应返回 componentKeywords 的全部键："+
			"得到 %v，运行时有 %d 个", supported, len(componentKeywords))
	}
	for _, k := range supported {
		if _, ok := componentKeywords[k]; !ok {
			t.Errorf("SupportedComponents 返回了运行时并不认识的组件 %q —— "+
				"校验会放行一个永远不生效的依赖", k)
		}
	}
	// 反方向：运行时认识的，必须都在校验放行范围内。
	for k := range componentKeywords {
		found := false
		for _, s := range supported {
			if s == k {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("运行时认识的组件 %q 不在 SupportedComponents 里 —— "+
				"合法配置会被校验拒掉", k)
		}
	}
}
