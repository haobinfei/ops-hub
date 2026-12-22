package rules

// 规则改名 → 排查手册失配告警（ADR 0005）。
//
// 排查手册（rca_playbook）按**告警规则名正则**匹配。规则中心允许改 name 并发布/回滚，
// 改名后旧手册可能静默不再命中 —— 与「这次故障恰好没匹配到手册」完全同形。
// 这里在发布/回滚成功后做一次只读比对：对每本启用手册，判断旧名是否命中、新名是否不再命中；
// 命中则返回警告文案（不阻断发布/回滚）。
//
// 正则语义必须与 RCA 读路径一致，走 PostgreSQL 的 `~`（见 internal/rca/playbook.go）；
// 单本历史手册正则非法时只跳过该手册（记录日志），不得影响发布/回滚结果。

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// RuleRename 是同一条规则在两个生效快照之间的改名项。
type RuleRename struct {
	ID      string
	OldName string
	NewName string
}

// PlaybookPattern 是一本启用且匹配模式非空的手册（按优先级/名称排好序）。
type PlaybookPattern struct {
	Name    string
	Pattern string
}

// MismatchMatcher 判断某个手册模式对旧名/新名是否命中。
// ok=false 表示该手册的正则/查询失败，调用方跳过这本手册（不影响其他手册）。
type MismatchMatcher func(pattern, oldName, newName string) (oldHit, newHit, ok bool)

// RenamedRules 提取改名项：只比较同名规则 ID；新增/删除/未改名不返回。
// 结果按规则 ID 排序，保证多个改名的警告顺序稳定。
func RenamedRules(before, after Snapshot) []RuleRename {
	oldNames := make(map[string]string, len(before.Rules))
	for _, r := range before.Rules {
		oldNames[r.ID] = r.Name
	}
	out := []RuleRename{}
	for _, r := range after.Rules {
		if oldName, ok := oldNames[r.ID]; ok && oldName != r.Name {
			out = append(out, RuleRename{ID: r.ID, OldName: oldName, NewName: r.Name})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// PlaybookMismatchWarnings 为每个改名的规则生成一条警告（仅当至少一本手册失配）。
// books 的顺序即响应中手册名列表的顺序（调用方按 priority DESC, name 排序）。
func PlaybookMismatchWarnings(renames []RuleRename, books []PlaybookPattern, match MismatchMatcher) []string {
	out := []string{}
	for _, rn := range renames {
		affected := []string{}
		seen := map[string]bool{}
		for _, b := range books {
			oldHit, newHit, ok := match(b.Pattern, rn.OldName, rn.NewName)
			if !ok {
				continue
			}
			if oldHit && !newHit && !seen[b.Name] {
				seen[b.Name] = true
				affected = append(affected, b.Name)
			}
		}
		if len(affected) == 0 {
			continue
		}
		out = append(out, fmt.Sprintf(
			"规则「%s」改名为「%s」后，以下启用中的排查手册可能不再匹配：%s",
			rn.OldName, rn.NewName, strings.Join(affected, "、")))
	}
	return out
}

// mismatchWarnings 读取启用中的手册并用 PostgreSQL 正则（与 RCA 同口径）比对。
// 任何查询失败都只记日志并降级（返回空/跳过），不影响已完成的发布/回滚。
func (s *Store) mismatchWarnings(ctx context.Context, before, after Snapshot) []string {
	renames := RenamedRules(before, after)
	if len(renames) == 0 {
		return []string{}
	}
	books := s.enabledPlaybookPatterns(ctx)
	if len(books) == 0 {
		return []string{}
	}
	match := func(pattern, oldName, newName string) (bool, bool, bool) {
		var oldHit, newHit bool
		err := s.pool.QueryRow(ctx,
			`SELECT $1::text ~ $2::text, $3::text ~ $2::text`,
			oldName, pattern, newName).Scan(&oldHit, &newHit)
		if err != nil {
			logx.Error("排查手册正则无法判定（跳过该手册的改名失配告警）",
				"pattern", pattern, "err", err)
			return false, false, false
		}
		return oldHit, newHit, true
	}
	return PlaybookMismatchWarnings(renames, books, match)
}

// enabledPlaybookPatterns 读取启用且 match_pattern 非空的手册。
// 排序与 RCA matchPlaybooks 的优先级一致（priority DESC），再按 name 稳定。
func (s *Store) enabledPlaybookPatterns(ctx context.Context) []PlaybookPattern {
	rows, err := s.pool.Query(ctx, `
		SELECT name, match_pattern FROM rca_playbook
		WHERE enabled AND match_pattern <> ''
		ORDER BY priority DESC, name ASC`)
	if err != nil {
		logx.Error("读取排查手册失败（跳过规则改名失配告警）", "err", err)
		return nil
	}
	defer rows.Close()
	out := []PlaybookPattern{}
	for rows.Next() {
		var p PlaybookPattern
		if err := rows.Scan(&p.Name, &p.Pattern); err != nil {
			logx.Error("读取排查手册行失败（跳过规则改名失配告警）", "err", err)
			return out
		}
		out = append(out, p)
	}
	if rows.Err() != nil {
		logx.Error("遍历排查手册失败（跳过规则改名失配告警）", "err", rows.Err())
	}
	return out
}
