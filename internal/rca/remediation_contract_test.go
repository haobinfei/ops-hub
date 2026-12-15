package rca

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// 自愈动作白名单的契约测试。
//
// 为什么这个测试很值钱：白名单在**两个地方**各存一份 ——
//
//	Go 侧   internal/rca/remediation.go 的 actionRegistry（执行侧，不信模型）
//	Python 侧 rca-agent/app/schemas/contract.py 的 AllowedActionType（产出侧）
//
// 两份清单必须逐字对齐。它们分叉的后果不是报错，而是**静默的**：
//
//	Python 新增一个动作、Go 没登记 → 神农开出一个「平台未登记该动作」的方，
//	 值班看到的像模型胡说，而实际事实是「动作是对的，平台还没接」。
//	Go 删掉一个动作、Python 还在产 → 上面那句反过来，同样看不出来。
//
// 所以这里逐字比对动作名，任何一侧独有都算失败。

// pythonContractPath 是 Python 侧契约文件的位置（相对仓库根）。
const pythonContractPath = "rca-agent/app/schemas/contract.py"

// TestActionWhitelistMatchesPython 逐字比对两侧的动作白名单。
func TestActionWhitelistMatchesPython(t *testing.T) {
	root := repoRootFromTests(t)
	p := filepath.Join(root, pythonContractPath)
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("读 Python 契约失败（%s）：%v\n"+
			"这个测试的价值就在「比对两侧」，读不到等于没有守门人 —— "+
			"路径变了必须改这里，不能让它静默失败", p, err)
	}
	py := pythonAllowedActions(t, string(raw))
	goSide := KnownRemediationActions()
	sort.Strings(goSide)
	sort.Strings(py)

	if len(py) == 0 {
		t.Fatal("从 contract.py 里一个动作名都没抽出来 —— 抽取逻辑失效了，" +
			"这种情况下两侧比对永远相等，等于没有守门人")
	}
	if strings.Join(goSide, " | ") != strings.Join(py, " | ") {
		t.Errorf("两侧动作白名单不一致：\n"+
			"  Go     (%d)：%s\n  Python (%d)：%s\n"+
			"分叉的后果是静默的 —— 神农开出平台未登记的动作，值班看到的像「模型胡说」，"+
			"而事实是「动作是对的、平台还没接」。两侧必须一起改",
			len(goSide), strings.Join(goSide, " / "),
			len(py), strings.Join(py, " / "))
	}
}

// pythonAllowedActions 从 AllowedActionType = Literal[...] 里抽出动作名。
//
// 不用正则表达式匹配引号：契约里的动作名现在都是 ASCII 标识符，
// 但抽取逻辑必须只认「Literal 块里的字符串字面量」，否则加一条注释
// （比如 `# 未来：scale_pool_size`）就会让这个测试误判成「Python 多了一个动作」。
// 所以照抄它自己的结构：从 `AllowedActionType = Literal[` 起，到配对的 `]` 止。
func pythonAllowedActions(t *testing.T, src string) []string {
	t.Helper()
	const marker = "AllowedActionType = Literal["
	i := strings.Index(src, marker)
	if i < 0 {
		t.Fatalf("contract.py 里找不到 %q —— 枚举被改名了？"+
			"这个测试必须跟着改，否则它比对的是一个不存在的记号", marker)
	}
	rest := src[i+len(marker):]
	end := strings.Index(rest, "]")
	if end < 0 {
		t.Fatalf("contract.py 的 Literal[ 没有闭合的 ]")
	}
	var out []string
	for _, line := range strings.Split(rest[:end], "\n") {
		// 逐行取：先砍掉行注释（注释里出现带引号的词不该被算作动作）
		if h := strings.Index(line, "#"); h >= 0 {
			line = line[:h]
		}
		s := strings.TrimSpace(strings.Trim(line, ","))
		// 只认成对引号包起来、且内部不含引号的字面量
		if len(s) >= 2 && (s[0] == '"' || s[0] == '\'') && s[len(s)-1] == s[0] {
			name := s[1 : len(s)-1]
			if name != "" && !strings.ContainsAny(name, "\"'") {
				out = append(out, name)
			}
		}
	}
	// 去重（同一动作被列两次时不要产生"不一致"的假报警）
	seen := map[string]bool{}
	uniq := make([]string, 0, len(out))
	for _, a := range out {
		if seen[a] {
			continue
		}
		seen[a] = true
		uniq = append(uniq, a)
	}
	return uniq
}

// repoRootFromTests 从测试的工作目录（internal/rca）回到仓库根。
//
// 用相对路径往上爬而不是写死绝对路径：这个仓库在 CI、本地、
// 容器里各有一份 checkout，绝对路径只会在其中一处对。
func repoRootFromTests(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("取工作目录失败: %v", err)
	}
	// internal/rca → 仓库根
	root := filepath.Join(wd, "..", "..")
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("从 %s 往上两级不是仓库根（找不到 go.mod）：%v", wd, err)
	}
	return root
}
