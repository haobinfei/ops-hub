package rules

import (
	"strings"
	"testing"
)

// 规则改名 → 排查手册失配告警的纯逻辑测试（ADR 0005）。
func TestRenamedRules(t *testing.T) {
	before := Snapshot{Rules: []RuleJSON{
		{ID: "a", Name: "旧A"}, {ID: "b", Name: "B"}, {ID: "c", Name: "将删"},
	}}
	after := Snapshot{Rules: []RuleJSON{
		{ID: "a", Name: "新A"}, {ID: "b", Name: "B"}, {ID: "d", Name: "新增"},
	}}
	got := RenamedRules(before, after)
	if len(got) != 1 || got[0].ID != "a" || got[0].OldName != "旧A" || got[0].NewName != "新A" {
		t.Fatalf("只应返回同 ID 且名称变化的项，得到 %+v", got)
	}
	if n := len(RenamedRules(Snapshot{}, Snapshot{Rules: []RuleJSON{{ID: "x", Name: "X"}}})); n != 0 {
		t.Errorf("首次发布（无旧版）不应产生改名警告，得到 %d 条", n)
	}
}

// pattern 命中的简化实现：用于表驱动测试，不涉及 PG。
func simpleMatch(subs []string) MismatchMatcher {
	return func(pattern, oldName, newName string) (bool, bool, bool) {
		for _, s := range subs {
			if s == pattern && (oldName == "old" || oldName == "old2") && newName == "new" {
				return true, false, true
			}
		}
		// 默认：pattern 等于旧名即命中旧名，等于新名即命中新名
		return pattern == oldName, pattern == newName, true
	}
}

func TestPlaybookMismatchWarnings(t *testing.T) {
	renames := []RuleRename{
		{ID: "r1", OldName: "old", NewName: "new"},
		{ID: "r2", OldName: "same", NewName: "same-ish"},
	}
	books := []PlaybookPattern{
		{Name: "OOM 手册", Pattern: "old"},
		{Name: "通用手册", Pattern: ".*"},
	}

	// 旧名命中、新名不命中 → 一条警告，带旧名/新名/受影响手册。
	got := PlaybookMismatchWarnings(renames[:1], books, func(pattern, old, new string) (bool, bool, bool) {
		return pattern == "old", pattern == "new", true
	})
	if len(got) != 1 || !strings.Contains(got[0], "old") || !strings.Contains(got[0], "new") ||
		!strings.Contains(got[0], "OOM 手册") {
		t.Fatalf("应产出一条带规则旧名/新名与手册名的警告，得到 %v", got)
	}
	if strings.Contains(got[0], "通用手册") {
		t.Errorf("都命中的手册不应进警告：%s", got[0])
	}

	// 两名都命中 / 都不命中 → 无警告。
	noWarn := PlaybookMismatchWarnings(renames[:1], books, func(pattern, old, new string) (bool, bool, bool) {
		return pattern == old || pattern == new, pattern == old || pattern == new, true
	})
	if len(noWarn) != 0 {
		t.Errorf("匹配结果一致时不应有警告，得到 %v", noWarn)
	}

	// 多本手册命中 → 名称按 books 顺序稳定汇总到一条。
	multi := PlaybookMismatchWarnings(renames[:1], []PlaybookPattern{
		{Name: "A 手册", Pattern: "old"}, {Name: "B 手册", Pattern: "old2"},
	}, func(pattern, old, new string) (bool, bool, bool) {
		return old == "old", false, true
	})
	if len(multi) != 1 || strings.Index(multi[0], "A 手册") > strings.Index(multi[0], "B 手册") {
		t.Errorf("多本手册应按 books 顺序汇总在同一条警告，得到 %v", multi)
	}

	// 非法正则（ok=false）只跳过该手册，不影响其他手册。
	skip := PlaybookMismatchWarnings(renames[:1], []PlaybookPattern{
		{Name: "坏手册", Pattern: "("}, {Name: "好手册", Pattern: "old"},
	}, func(pattern, old, new string) (bool, bool, bool) {
		if pattern == "(" {
			return false, false, false
		}
		return true, false, true
	})
	if len(skip) != 1 || strings.Contains(skip[0], "坏手册") || !strings.Contains(skip[0], "好手册") {
		t.Errorf("非法正则手册应被跳过，只报可判定的手册，得到 %v", skip)
	}

	// 未改名/新增/删除 → 不产生警告。
	if n := len(PlaybookMismatchWarnings(RenamedRules(Snapshot{Rules: []RuleJSON{{ID: "r1", Name: "x"}}},
		Snapshot{Rules: []RuleJSON{{ID: "r1", Name: "x"}}}), books, simpleMatch(nil))); n != 0 {
		t.Errorf("未改名不应产生警告，得到 %d 条", n)
	}
}
