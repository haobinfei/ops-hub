package model

// 离线评估集（PRD 02 · M7 / PRD 05 §六.6）。
//
// 用户 2026-12-11 拍板「先回放后灰度」：
//   ① 从 core_tickets + core_ticket_alerts + rca_finding 导出候选 case（无需人工）
//   ② 人工标三个标签（real_incident / threshold / data_missing）
//   ③ 用标注集算"模型建议与人工判断的一致率"
//   ④ 灰度积累作持续补充，不替代起始集
//
// 导出与标注**分两步**是刻意的：导出一批不需要人工，标注要。
// 合成一步会逼着导出时硬填一个假标签 —— 比空着危险得多（一致率会算进假标签）。

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

// EvalCase 一个评估用例。
type EvalCase struct {
	TicketID  string `json:"ticket_id"`
	Title     string `json:"title"`      // 来自 core_tickets.title，给标注的人看
	RuleName  string `json:"rule_name"`  // 主告警的规则名
	AlertN    int    `json:"alert_n"`    // 这张单关联了几条告警
	CreatedAt string `json:"created_at"` // 单的创建时间

	// 模型当时说的 —— 与 label **不是一回事**（verdict 是模型说的，label 是人标的）。
	// 页面两列并列显示，一致性就是这两列比出来的。
	Verdict string `json:"verdict"`

	Label     string `json:"label"` // 空 = 还没标注
	Source    string `json:"source"`
	Note      string `json:"note"`
	LabeledBy string `json:"labeled_by"`
	LabeledAt string `json:"labeled_at"`
}

// EvalStore 评估集的仓储。
type EvalStore struct {
	pool *pgxpool.Pool
}

func NewEvalStore(pool *pgxpool.Pool) *EvalStore { return &EvalStore{pool: pool} }

// SeedReplay 把历史单导成候选 case（source='replay'）。
//
// 只导「有模型 verdict 的单」：没有 verdict 的 case 无法用于"模型建议好不好"的评估
// （比的是模型说的与人工标的是否一致），把它导进来只会让标注者白标一遍。
//
// ON CONFLICT DO NOTHING：**绝不能覆盖已有标注**。
// 覆盖的话每跑一次导出就把人标的标签清空了，而页面上看不出区别
// （case 还在、只是标签没了），标注者的工作静默丢失。
func (e *EvalStore) SeedReplay(ctx context.Context) (int64, error) {
	tag, err := e.pool.Exec(ctx, `
		INSERT INTO core_model_eval_cases (ticket_id, source, note)
		SELECT f.ticket_id, 'replay', ''
		FROM rca_finding f
		JOIN core_tickets t ON t.id = f.ticket_id
		WHERE f.verdict <> '' AND f.status = 'done'
		GROUP BY f.ticket_id
		ON CONFLICT (ticket_id) DO NOTHING`)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// ListCases 读 case 列表。labeled 三态："" 全部 / "yes" 已标 / "no" 未标。
func (e *EvalStore) ListCases(ctx context.Context, source string, labeled string, limit int) ([]EvalCase, error) {
	if limit <= 0 {
		limit = 200
	}
	if limit > 1000 {
		limit = 1000
	}
	rows, err := e.pool.Query(ctx, `
		SELECT c.ticket_id, coalesce(t.title,''),
		       -- 规则名在主告警上，不在 core_tickets（那张表没有 rule_name 列）。
		       -- 取 role='root' 的那条：症状告警的规则名对标注没帮助。
		       coalesce((SELECT a.rule_name FROM core_ticket_alerts a
		                 WHERE a.ticket_id = c.ticket_id AND a.rule_name <> ''
		                 ORDER BY (a.role = 'root') DESC, a.first_seen LIMIT 1), ''),
		       (SELECT count(*) FROM core_ticket_alerts a WHERE a.ticket_id = c.ticket_id),
		       to_char(t.created_at, 'YYYY-MM-DD HH24:MI'),
		       coalesce((SELECT f.verdict FROM rca_finding f
		                 WHERE f.ticket_id = c.ticket_id AND f.verdict <> ''
		                 ORDER BY f.created_at DESC LIMIT 1), ''),
		       coalesce(c.label,''), c.source, c.note, c.labeled_by,
		       to_char(c.labeled_at, 'YYYY-MM-DD HH24:MI')
		FROM core_model_eval_cases c
		JOIN core_tickets t ON t.id = c.ticket_id
		WHERE ($1 = '' OR c.source = $1)
		  AND ($2 = '' OR ($2 = 'yes' AND c.label IS NOT NULL) OR ($2 = 'no' AND c.label IS NULL))
		ORDER BY t.created_at DESC
		LIMIT $3`, source, labeled, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []EvalCase{}
	for rows.Next() {
		var c EvalCase
		if err := rows.Scan(&c.TicketID, &c.Title, &c.RuleName, &c.AlertN,
			&c.CreatedAt, &c.Verdict, &c.Label, &c.Source, &c.Note,
			&c.LabeledBy, &c.LabeledAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// LabelCase 标一条 case。
//
// label 只允许三个值（与 PRD 原文一致）。也允许传空串表示"撤销标注" ——
// 标错了要能改回来，否则标注者只能找 DBA 改库。
func (e *EvalStore) LabelCase(ctx context.Context, ticketID, label, note, by string) (int64, error) {
	clean := strings.TrimSpace(label)
	if clean == "" {
		// 撤销：把 label 与标注者一起清空（留着 labeled_by 会让人以为标过）。
		tag, err := e.pool.Exec(ctx, `
			UPDATE core_model_eval_cases
			SET label = NULL, note = $2, labeled_by = '', labeled_at = NULL
			WHERE ticket_id = $1`, ticketID, note)
		if err != nil {
			return 0, err
		}
		return tag.RowsAffected(), nil
	}
	if !validLabel(clean) {
		return 0, fmt.Errorf("标签只能是 real_incident / threshold / data_missing，实际 %q", clean)
	}
	tag, err := e.pool.Exec(ctx, `
		UPDATE core_model_eval_cases
		SET label = $2, note = $3, labeled_by = $4, labeled_at = now()
		WHERE ticket_id = $1`, ticketID, clean, note, by)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// validLabel 三个标签的唯一判据。
func validLabel(s string) bool {
	switch s {
	case "real_incident", "threshold", "data_missing":
		return true
	}
	return false
}

// EvalStats 评估集的统计结论。
type EvalStats struct {
	// Total / Labeled / Unlabeled 三态计数。
	Total     int `json:"total"`
	Labeled   int `json:"labeled"`
	Unlabeled int `json:"unlabeled"`
	// Agreement：模型 verdict 与人工 label **完全一致**的比例。
	// 只在**已标注**的样本上算。
	Agreement Agreement `json:"agreement"`
	// Confusion 是二维混淆：confusion[模型verdict][人工label] = 条数。
	// 只给一个总一致率是不够的：模型全猜 real_incident 时，
	// 在 real_incident 占多数的样本上也能拿到不错的数，而它其实什么都没判。
	Confusion map[string]map[string]int `json:"confusion"`
}

// Stats 算评估集统计。
//
// 两条口径：
//   - 一致率的分母是**已标注**的（未标注不能算成"模型错"，
//     与 AgreementOf 排除 pending 同一口径）。
//   - 无样本时 Labeled=0，页面显示「暂无标注」而不是 0%。
//
// 聚合逻辑抽在 pureStats 里：它是这个功能**唯一有判断**的地方
// （哪些算进分母、怎么算一致），埋在带 DB 的循环里就无法单测 ——
// 本项目在 #13 已经踩过一次（badgeFrom 的 -1 埋在循环里，注入时无测试变红）。
func (e *EvalStore) Stats(ctx context.Context) (EvalStats, error) {
	rows, err := e.pool.Query(ctx, `
		SELECT coalesce(c.label,''),
		       coalesce((SELECT f.verdict FROM rca_finding f
		                 WHERE f.ticket_id = c.ticket_id AND f.verdict <> ''
		                 ORDER BY f.created_at DESC LIMIT 1), '')
		FROM core_model_eval_cases c`)
	if err != nil {
		return EvalStats{}, err
	}
	defer rows.Close()

	var pairs []LabelVerdict
	for rows.Next() {
		var label, verdict string
		if err := rows.Scan(&label, &verdict); err != nil {
			return EvalStats{}, err
		}
		pairs = append(pairs, LabelVerdict{Label: label, Verdict: verdict})
	}
	if err := rows.Err(); err != nil {
		return EvalStats{}, err
	}
	return pureStats(pairs), nil
}

// LabelVerdict 一条 case 的（人工标签，模型 verdict）。
type LabelVerdict struct {
	Label   string // 空 = 还没标注
	Verdict string // 模型说的
}

// pureStats 是评估集统计的**唯一实现**（纯函数，可单测）。
func pureStats(pairs []LabelVerdict) EvalStats {
	st := EvalStats{Confusion: map[string]map[string]int{}}
	for _, p := range pairs {
		st.Total++
		if p.Label == "" {
			// 未标注的**不进分母**：把它算成"模型错"会把一致率压低，
			// 而低的那个数反映的是"人还没标"，不是"模型不准"。
			st.Unlabeled++
			continue
		}
		st.Labeled++
		if p.Verdict == p.Label {
			st.Agreement.Accepted++
		}
		if st.Confusion[p.Verdict] == nil {
			st.Confusion[p.Verdict] = map[string]int{}
		}
		st.Confusion[p.Verdict][p.Label]++
	}
	st.Agreement.Decided = st.Labeled
	if st.Labeled > 0 {
		st.Agreement.Rate = float64(st.Agreement.Accepted) / float64(st.Labeled)
	}
	return st
}
