package core

// INSERT 的列清单与 VALUES 值个数必须一致 —— 全仓自动核对。
//
// 为什么值得单独立一条测试：本项目在"列清单与另一处不匹配"上出过
// 至少两次 500 级事故（PRD 05 #19 的工单页、以及 2026-12-11 的
// playbookCols）。这一条把范围从"某个查询"扩到"所有 INSERT"，
// 因为加列时的动作永远是"改一处、忘另一处"。
//
// 判据是**真的把两条清单解析出来逐项比个数**，不是"出现过某列名"：
// 后者在同一个 INSERT 里必然命中，什么也挡不住。
// 解析只处理本项目实际形态（列清单与 VALUES 都在同一对括号里、
// 不嵌套子查询），遇到解析不出 `)` 就跳过而不是误报。

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var insertRe = regexp.MustCompile(`(?i)INSERT\s+INTO\s+(core_\w+)\s*\(`)

// balancedEnd 返回从 src[start]=='(' 开始配对的右括号下标，找不到返回 -1。
func balancedEnd(src string, start int) int {
	depth := 0
	for i := start; i < len(src); i++ {
		switch src[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// topLevelSplit 按顶层逗号切成项（忽略括号内的逗号，如 lpad(...,3,'0')）。
func topLevelSplit(s string) []string {
	var out []string
	depth, cur := 0, strings.Builder{}
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
		}
		if s[i] == ',' && depth == 0 {
			if t := strings.TrimSpace(cur.String()); t != "" {
				out = append(out, t)
			}
			cur.Reset()
			continue
		}
		cur.WriteByte(s[i])
	}
	if t := strings.TrimSpace(cur.String()); t != "" {
		out = append(out, t)
	}
	return out
}

// TestInsertColumnCountMatchesValues 扫全仓源码，核对每条 INSERT 的两侧个数。
//
// 覆盖 internal/ 下所有非测试 .go。行内 SQL（写成一行的）与反引号多行
// SQL 都能命中，因为判据只看括号配对。
func TestInsertColumnCountMatchesValues(t *testing.T) {
	root := ".." // internal/core 的上一级 = internal
	var checked int

	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		// 剥注释：注释里写示例 SQL 不该被当成真语句。
		src := stripLineComments(string(raw))

		for _, m := range insertRe.FindAllStringSubmatchIndex(src, -1) {
			table := src[m[2]:m[3]]
			lp := m[1] - 1 // 左侧那个 '('
			if lp < 0 || src[lp] != '(' {
				continue
			}
			le := balancedEnd(src, lp)
			if le < 0 {
				continue
			}
			cols := topLevelSplit(src[lp+1 : le])

			vi := strings.Index(strings.ToUpper(src[le:]), "VALUES")
			if vi < 0 {
				// INSERT ... SELECT：没有 VALUES，本测试不适用。
				continue
			}
			vs := le + vi + len("VALUES")
			for vs < len(src) && src[vs] != '(' {
				vs++
			}
			if vs >= len(src) {
				continue
			}
			ve := balancedEnd(src, vs)
			if ve < 0 {
				continue
			}
			vals := topLevelSplit(src[vs+1 : ve])

			checked++
			if len(cols) != len(vals) {
				t.Errorf("%s:\n  INSERT INTO %s 的列有 %d 项，VALUES 有 %d 项 —— 必须一致。\n  "+
					"列清单: %s\n  值清单: %s\n"+
					"这类错位在编译期与 vet 期都不报，只在真访问那个接口时炸（页面显示「查询失败」）",
					path, table, len(cols), len(vals),
					strings.Join(cols, ", "), strings.Join(vals, ", "))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("遍历源码失败: %v", err)
	}
	if checked < 30 {
		t.Fatalf("只核对到 %d 条 INSERT，扫描逻辑可能失效了（目录结构变了？）", checked)
	}
}
