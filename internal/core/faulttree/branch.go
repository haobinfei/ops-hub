package faulttree

// 分支（fault_branches）的读写与校验 —— US-601 的配置面。
//
// 放在 faulttree 包而不是 core：条件的合法性判据在 ParseBranch（eval.go），
// 读写必须在同一个包里调它。放到 core 去写，就会要么导入 faulttree 只为校验，
// 要么在 core 里再抄一份条件判据 —— 而"一份判据两处实现"正是本项目反复踩的坑。
//
// 写路径必须校验，理由是读路径的容错是**静默**的：Evaluate 遇到解析失败的分支
// 只会 continue（不能让一张单的求值炸掉），所以一条非法配置存进去的表现是
// "页面显示已保存、但该分支永远不命中" —— 与"这次故障确实不是这一类"完全同形。
// 校验放在写入侧，是让这类错误在**保存时**就报出来。

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// ValidateBranch 校验一条分支配置，返回可直接落库的规范形式。
//
// 复用 ParseBranch（而不是另写一套），保证"能存进去的"与"能被求值读懂的"
// 是同一个集合。id / class 由调用方（handler）从路径与请求体取好。
func ValidateBranch(b Branch) (Branch, error) {
	b.ID = strings.TrimSpace(b.ID)
	b.FaultClass = strings.TrimSpace(b.FaultClass)
	if b.ID == "" {
		return Branch{}, fmt.Errorf("分支 id 必填")
	}
	if b.FaultClass == "" {
		return Branch{}, fmt.Errorf("必须指定所属类别")
	}
	// 条件为空的处理：库里存的可能是 NULL/空串（0031 的默认是 '{}'）。
	// 交给 ParseBranch 判 —— 它会报"没有任何条件"，正是我们要的结论。
	if len(b.Conditions) == 0 {
		b.Conditions = json.RawMessage(`{}`)
	}
	if _, err := ParseBranch(b.ID, b.FaultClass, b.Conditions, b.Position); err != nil {
		return Branch{}, err
	}
	// Runbook 缺省从条件里的 runbook 取（ParseBranch 支持 conditions.runbook）。
	// 两处都能写是历史原因：列是早期就有的，后来条件里也允许带一份。
	// 求值时列优先（见 Evaluate），所以这里把条件里那份提上来保持一致，
	// 免得"页面上填的"与"实际用的"不是一个。
	if strings.TrimSpace(b.Runbook) == "" {
		b.Runbook = runbookInConditions(b.Conditions)
	}
	return b, nil
}

// runbookInConditions 取 conditions.runbook（无则空串）。
func runbookInConditions(conditions []byte) string {
	var raw struct {
		Runbook string `json:"runbook"`
	}
	if len(conditions) == 0 {
		return ""
	}
	if err := json.Unmarshal(conditions, &raw); err != nil {
		return ""
	}
	return strings.TrimSpace(raw.Runbook)
}

// ------------- 读写 -------------

// ListBranches 读全部分支（含未启用的）—— 配置页要能看到并重新启用它们，
// 只列启用的会让"禁用的分支"在页面上彻底消失，改不回来。
func (r *Resolver) ListBranches(ctx context.Context) ([]Branch, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT id, fault_class, conditions, runbook, position, enabled
		FROM fault_branches ORDER BY position, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Branch{}
	for rows.Next() {
		var b Branch
		if err := rows.Scan(&b.ID, &b.FaultClass, &b.Conditions, &b.Runbook, &b.Position, &b.Enabled); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// UpsertBranch 保存一条分支（校验通过才落库）。
func (r *Resolver) UpsertBranch(ctx context.Context, b Branch) error {
	b, err := ValidateBranch(b)
	if err != nil {
		return err
	}
	_, err = r.pool.Exec(ctx, `
		INSERT INTO fault_branches (id, fault_class, conditions, runbook, position, enabled, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6, now())
		ON CONFLICT (id) DO UPDATE
		SET fault_class=$2, conditions=$3, runbook=$4, position=$5, enabled=$6, updated_at=now()`,
		b.ID, b.FaultClass, b.Conditions, b.Runbook, b.Position, b.Enabled)
	if err == nil {
		r.loaded = time.Time{} // 失效缓存，下次访问重载
	}
	return err
}

// DeleteBranch 删除一条分支，返回受影响行数。
//
// 返回行数是为了让调用方能区分「删掉了」与「这个 id 本来就不存在」。
// 都回 ok 的话，页面上"点了删除、提示成功、刷新后行还在"看起来像权限问题，
// 而真实原因是那个 id 早就不在了（或路径参数为空）。
func (r *Resolver) DeleteBranch(ctx context.Context, id string) (int64, error) {
	// 空 id 直接拒：`DELETE ... WHERE id = ''` 影响 0 行且不报错，
	// 调用方会把它读成"删掉了"。而空 id 来自路径参数缺失，很容易发生。
	if strings.TrimSpace(id) == "" {
		return 0, fmt.Errorf("分支 id 不能为空")
	}
	tag, err := r.pool.Exec(ctx, `DELETE FROM fault_branches WHERE id=$1`, id)
	if err != nil {
		return 0, err
	}
	r.loaded = time.Time{}
	return tag.RowsAffected(), nil
}
