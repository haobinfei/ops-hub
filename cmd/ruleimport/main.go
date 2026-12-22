// ruleimport 是规则中心的一次性导入工具（ADR 0003 实施顺序第 1 步）：
// 把现有 YAML 规则目录导入为 version 1，并把旧 fault_rule_map 的 glob 桶
// 自动转成 implies 等价簇边（低置信、待人工删改）。
//
// 用法：
//
//	DATABASE_URL=... go run ./cmd/ruleimport -dir /path/to/rules
//
// 触发前请先 pg_dump；已有生效版本时会拒绝重复导入。
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"github.com/haobinfei/ops-hub/internal/core/audit"
	"github.com/haobinfei/ops-hub/internal/core/rules"
	"github.com/haobinfei/ops-hub/internal/platform/db"
)

func main() {
	dir := flag.String("dir", os.Getenv("ALERT_RULES_DIR"), "YAML 规则目录")
	flag.Parse()
	if *dir == "" {
		fmt.Fprintln(os.Stderr, "缺 -dir（或 ALERT_RULES_DIR）")
		os.Exit(2)
	}
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		fmt.Fprintln(os.Stderr, "DATABASE_URL 未设置")
		os.Exit(2)
	}
	ctx := context.Background()
	pool, err := db.Open(ctx, dsn)
	if err != nil {
		fmt.Fprintf(os.Stderr, "连接数据库失败: %v\n", err)
		os.Exit(1)
	}
	defer pool.Close()
	if err := db.Migrate(ctx, pool); err != nil {
		fmt.Fprintf(os.Stderr, "迁移失败: %v\n", err)
		os.Exit(1)
	}
	store := rules.NewStore(pool, audit.New(pool))
	rep, err := store.ImportYAML(ctx, *dir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "导入失败: %v\n", err)
		os.Exit(1)
	}
	b, _ := json.MarshalIndent(rep, "", "  ")
	fmt.Println(string(b))
	if len(rep.UnmatchedGlobs) > 0 {
		fmt.Fprintf(os.Stderr, "⚠️ 有 %d 个 glob 模式未匹配到任何规则（见 unmatched_globs），请人工核对\n", len(rep.UnmatchedGlobs))
	}
}
