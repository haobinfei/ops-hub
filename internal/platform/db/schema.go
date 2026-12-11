package db

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

// CheckSchema 核对库里的表与列是否满足 expect 声明。
//
// expect 的键是表名，值是该表**必须存在**的列（nil / 空表示只要求表存在）。
// 语义是「至少要有」：多出来的表与列一律不管 —— 迁移只增不减，历史遗留列到处都是，
// 反过来要求"不多不少"只会把检查变成一份需要跟着迁移改的清单。
//
// 为什么必须在启动期查一次：迁移文件与代码在同一个仓库，但**两者会分叉**。
// 2026-12-11 生产实测抓到的三个 500 就是这么来的 ——
//
//	① /api/v1/my-incidents   查 core_tickets.app_owner，该列没有任何迁移建过
//	② /api/v1/config/playbooks 裸时间列扫进 string（类型对不上，这一条查列查不出）
//	③ /api/v1/alerts/metrics 用旧列名 e.busi_group_id（0023 已改名 team_name）
//
// 编译过、vet 过、单测全绿，只在真被请求时才在 SQL 层炸，而接口只回一句
// 「查询失败」—— 用户能给的只有"这个页面打不开"，排查要从数据库往上翻。
// 这类分叉在启动期暴露的代价是「进程拒绝起来 + 日志点名」，
// 而不是上线后靠人一个个点页面。
//
// 注意它**不等于** rcad 的 waitForSchema：rcad 不跑迁移，等的是"别的进程把表建好"，
// 所以要 2 分钟轮询。cored 自己刚跑完迁移，没有"等"这回事，缺就是缺，直接失败。
func CheckSchema(ctx context.Context, pool *pgxpool.Pool, expect map[string][]string) error {
	// 一次取全库列。用 information_schema.columns 而不是 pg_catalog：
	// 这两列都是非空 text，扫进 string 没有 NULL 风险（本项目在"可空列扫进
	// 非指针类型"上栽过 —— 见 rca.rerun_of，这里不想再引入一个可空列）。
	// 表的集合由这些行的表名去重得到：PG 的表至少有一列，不会漏表。
	rows, err := pool.Query(ctx, `
		SELECT table_name, column_name
		FROM information_schema.columns
		WHERE table_schema = 'public'`)
	if err != nil {
		return fmt.Errorf("读取表结构: %w", err)
	}
	defer rows.Close()

	have := map[string]map[string]bool{}
	for rows.Next() {
		var tbl, col string
		if err := rows.Scan(&tbl, &col); err != nil {
			return fmt.Errorf("读取表结构: %w", err)
		}
		if have[tbl] == nil {
			have[tbl] = map[string]bool{}
		}
		have[tbl][col] = true
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("读取表结构: %w", err)
	}
	return checkMissing(have, expect)
}

// checkMissing 是 CheckSchema 的纯函数部分：比对"库里有什么"与"代码要什么"。
//
// 拆出来是为了能直接单测 —— 缺表 / 缺列 / 只查表三种形态喂两个 map 就能验，
// 不需要真连库（本项目还没有真库测试，见 #19）。
func checkMissing(have map[string]map[string]bool, expect map[string][]string) error {
	var missingTables, missingCols []string
	for tbl, cols := range expect {
		got, ok := have[tbl]
		if !ok {
			missingTables = append(missingTables, tbl)
			continue
		}
		for _, c := range cols {
			if !got[c] {
				missingCols = append(missingCols, tbl+"."+c)
			}
		}
	}
	if len(missingTables) == 0 && len(missingCols) == 0 {
		return nil
	}

	// 排序：map 迭代顺序随机，不排的话同一份缺失每次报出来的顺序都不同，
	// 看日志的人会以为是两次不同的故障。
	sort.Strings(missingTables)
	sort.Strings(missingCols)

	var b strings.Builder
	b.WriteString("库表结构与代码要求不符，拒绝启动")
	if len(missingTables) > 0 {
		b.WriteString("\n  缺表: " + strings.Join(missingTables, ", "))
	}
	if len(missingCols) > 0 {
		b.WriteString("\n  缺列: " + strings.Join(missingCols, ", "))
	}
	b.WriteString("\n  通常是代码与迁移分叉了：代码引用了一个没有任何迁移创建的列（或表）。" +
		"\n  要么补一个迁移把它建出来，要么把代码改回库里的名字。")
	return errors.New(b.String())
}
