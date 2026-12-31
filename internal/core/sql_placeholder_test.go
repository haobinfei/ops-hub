package core

// SQL 占位符 $N 必须从 1 连续编号 —— 全仓静态核对。
//
// 起因（2026-12-31 真实事故）：netflow 开关的 UPDATE 写成了
//   SET enabled = $2, updated_by = $3
// 漏了 $1。编译、vet、INSERT 列数核对全都不报（那条测试只看 INSERT...VALUES），
// 直到上线第一次点「保存」才炸出 SQLSTATE 42P18
// （could not determine data type of parameter $1）。
//
// 规则：一个 SQL 串里出现的最大 $N，则 1..N 每个都必须至少出现一次。
// 只扫含 SQL 关键字（INSERT/UPDATE/DELETE/SELECT）的反引号原始字符串，
// 别的地方的 $1（正则替换串等）不碰。
//
// 已知盲区：一个原始字符串里塞多条各自从 $1 起的 SQL 会误报；
// 真有这种写法时拆开写或在此处加豁免注释。

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

var (
	rawStringRe   = regexp.MustCompile("`([^`]*)`")
	placeholderRe = regexp.MustCompile(`\$(\d+)`)
	sqlKeywordRe  = regexp.MustCompile(`(?i)\b(INSERT\s+INTO|UPDATE\s+\w+\s+SET|DELETE\s+FROM)\b`)
	// 被 `+ 变量 +` 串起来的 raw string 链是同一条 SQL（如 `SET status = $2` + extraSet + ` WHERE id = $1`），
	// 必须合并后再核对，否则会把「$1 在另一段」误判成跳号。
	chainRe = regexp.MustCompile("`[^`]*`(?:\\s*\\+\\s*[A-Za-z_][A-Za-z0-9_.]*\\s*\\+\\s*`[^`]*`)+")
)

func TestSQLPlaceholdersAreContiguous(t *testing.T) {
	root := ".."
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
		// 剥注释：注释里的示例 SQL 不算
		src := stripLineComments(string(raw))

		// 先标记拼接链覆盖的区间：链整体查一次，链外的单个 raw string 各查一次。
		type span struct{ start, end int }
		var chainSpans []span
		for _, m := range chainRe.FindAllStringSubmatchIndex(src, -1) {
			chainSpans = append(chainSpans, span{m[0], m[1]})
		}
		inChain := func(start, end int) bool {
			for _, s := range chainSpans {
				if start >= s.start && end <= s.end {
					return true
				}
			}
			return false
		}

		check := func(sql string) {
			if !sqlKeywordRe.MatchString(sql) {
				return
			}
			maxN := 0
			seen := map[int]bool{}
			for _, p := range placeholderRe.FindAllStringSubmatch(sql, -1) {
				n, _ := strconv.Atoi(p[1])
				seen[n] = true
				if n > maxN {
					maxN = n
				}
			}
			if maxN == 0 {
				return
			}
			checked++
			for i := 1; i <= maxN; i++ {
				if !seen[i] {
					head := strings.TrimSpace(sql)
					if len(head) > 120 {
						head = head[:120] + "..."
					}
					t.Errorf("%s: SQL 串用了 $%d 但没引用 $%d —— PG 会报 SQLSTATE 42P18"+
						"（could not determine data type of parameter $%d），占位符必须从 $1 连续编号。\n片段: %s",
						path, maxN, i, i, head)
				}
			}
		}

		for _, m := range chainRe.FindAllStringSubmatchIndex(src, -1) {
			check(src[m[0]:m[1]])
		}
		for _, m := range rawStringRe.FindAllStringSubmatchIndex(src, -1) {
			if inChain(m[0], m[1]) {
				continue
			}
			check(src[m[2]:m[3]])
		}
		return nil
	})
	if err != nil {
		t.Fatalf("遍历源码失败: %v", err)
	}
	if checked < 20 {
		t.Fatalf("只核对到 %d 条含参数的 SQL，扫描逻辑可能失效了（目录结构变了？）", checked)
	}
}
