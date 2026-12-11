package model

// 建议与评估集的持久化。
//
// 放在 model 包而不是 core：写建议的纪律（同目标取代旧 pending、冻结输入快照、
// 一致率只算已处置）都是**领域规则**，不是接口细节。放 core 会让接口层
// 同时承担"翻译 HTTP"与"守领域纪律"两件事，而后者在别处也要用（rcad 生成建议）。

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Suggestion 一条模型建议（core_model_suggestions 的一行）。
type Suggestion struct {
	ID         string     `json:"id"`
	Kind       Kind       `json:"kind"`
	KindLabel  string     `json:"kind_label"`
	Target     string     `json:"target"`
	Payload    Payload    `json:"payload"`
	Rationale  string     `json:"rationale"`
	Confidence *float64   `json:"confidence"` // nil = 模型没给（不伪装成 0.5）
	Status     Status     `json:"status"`
	Inputs     Payload    `json:"inputs"`
	AppliedRef string     `json:"applied_ref"`
	DecidedBy  string     `json:"decided_by"`
	DecidedAt  *time.Time `json:"decided_at"`
	CreatedAt  time.Time  `json:"created_at"`

	// 以下是**派生**字段，不落库（落库就是同一件事存两份、必然漂移）。
	// 页面要显示它们，所以在读取时算好一起下发。
	Action        Action   `json:"action,omitempty"`
	Effect        Effect   `json:"effect"`
	Adoption      Adoption `json:"adoption"`
	AdoptionNote  string   `json:"adoption_note"`
	AdoptionReady bool     `json:"adoption_ready"` // adoption == one_click
}

// Store 建议与评估集的仓储。
type Store struct {
	pool *pgxpool.Pool
}

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

const suggestionCols = `id, kind, target, payload, rationale, confidence, status,
	inputs, applied_ref, decided_by, decided_at, created_at`

// ListSuggestions 读建议列表。
//
// status 空串 = 全部。kind 空串 = 全部。
// limit 为 0 用默认 100；**永远夹住上限**（防一次拉全表）——
// 与 incident_list.go 的 IncidentLimit 同一口径。
func (s *Store) ListSuggestions(ctx context.Context, status string, kind string, limit int) ([]Suggestion, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	// 参数化而不是拼字符串：status/kind 来自 URL。
	rows, err := s.pool.Query(ctx, `
		SELECT `+suggestionCols+`
		FROM core_model_suggestions
		WHERE ($1 = '' OR status = $1)
		  AND ($2 = '' OR kind = $2)
		ORDER BY created_at DESC, id
		LIMIT $3`, status, kind, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []Suggestion{}
	for rows.Next() {
		sg, err := scanSuggestion(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sg)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// 派生字段要**批量**算：每行的 adoption 依赖它所属 effect 的一致率，
	// 逐行查一次库就是 N+1（本项目在 #12 已经踩过这个）。
	if err := s.finish(ctx, out); err != nil {
		return nil, err
	}
	return out, nil
}

// scanSuggestion 读一行。payload / inputs 走 UnmarshalPayload，
// 不走 pgx 的 jsonb→map 直扫 —— 那样会在空值时给出 nil map，上层写它就 panic。
func scanSuggestion(rows pgx.Rows) (Suggestion, error) {
	var sg Suggestion
	var payload, inputs []byte
	if err := rows.Scan(&sg.ID, &sg.Kind, &sg.Target, &payload, &sg.Rationale,
		&sg.Confidence, &sg.Status, &inputs, &sg.AppliedRef,
		&sg.DecidedBy, &sg.DecidedAt, &sg.CreatedAt); err != nil {
		return sg, err
	}
	var err error
	if sg.Payload, err = UnmarshalPayload(payload); err != nil {
		// 坏 payload 不能让整页 500：标成"内容不可读"，页面仍能看到其余建议。
		// 但**不能静默**（静默的话它会显示成一条 payload 为空的建议，
		// 看起来像"模型没给内容"，而真相是存进去的 JSON 坏了）。
		return sg, fmt.Errorf("建议 %s 的 payload 不是合法 JSON: %w", sg.ID, err)
	}
	if sg.Inputs, err = UnmarshalPayload(inputs); err != nil {
		return sg, fmt.Errorf("建议 %s 的 inputs 不是合法 JSON: %w", sg.ID, err)
	}
	return sg, nil
}

// finish 批量补派生字段（kind 中文名 / action / effect / adoption）。
func (s *Store) finish(ctx context.Context, list []Suggestion) error {
	if len(list) == 0 {
		return nil
	}
	// 按 effect 分组算一致率：一次查询取回全部已处置决策。
	decisions, err := s.Decisions(ctx)
	if err != nil {
		return err
	}
	byEffect := map[Effect]Agreement{}
	for effect := range effectSet(decisions) {
		byEffect[effect] = AgreementOf(effect, decisions)
	}
	for i := range list {
		sg := &list[i]
		sg.KindLabel = KindLabel(sg.Kind)
		sg.Action = ActionOf(sg.Kind, sg.Payload)
		sg.Effect = EffectOf(sg.Kind, sg.Action)
		// 一致率查不到（这一档还没有任何已处置记录）= 零值 = 样本不足 → 影子。
		sg.Adoption = AdoptionFor(sg.Kind, sg.Action, byEffect[sg.Effect])
		sg.AdoptionNote = AdoptionNote(sg.Adoption, sg.Effect)
		sg.AdoptionReady = sg.Adoption == AdoptionOneClick
	}
	return nil
}

// effectSet 取一组决策里出现过的全部 effect。
func effectSet(rows []Decision) map[Effect]struct{} {
	out := map[Effect]struct{}{}
	for _, r := range rows {
		out[EffectOf(r.Kind, r.Action)] = struct{}{}
	}
	return out
}

// Decisions 读全部**已处置**的建议，供一致率统计。
//
// 只取 accepted/rejected —— pending 进来会把一致率稀释（见 AgreementOf 的注释）。
// 也**不含**禁区的那些（它们的采纳按钮压根不存在，混进来只会把分母做大）。
func (s *Store) Decisions(ctx context.Context) ([]Decision, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT kind, payload, status FROM core_model_suggestions
		WHERE status IN ('accepted', 'rejected')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Decision{}
	for rows.Next() {
		var kind Kind
		var status Status
		var payload []byte
		if err := rows.Scan(&kind, &payload, &status); err != nil {
			return nil, err
		}
		p, err := UnmarshalPayload(payload)
		if err != nil {
			// 一致率统计里坏 payload 只影响 action 的取出。
			// 用空 payload 继续（action 会是空串 → effect 归最严一档），
			// 而不是让整个统计失败 —— 统计挂了页面就一条都不显示。
			p = Payload{}
		}
		out = append(out, Decision{
			Kind:     kind,
			Action:   ActionOf(kind, p),
			Accepted: status == StatusAccepted,
		})
	}
	return out, rows.Err()
}

// AgreementByEffect 一次算好各档一致率，给页面显示。
func (s *Store) AgreementByEffect(ctx context.Context) (map[string]Agreement, error) {
	decisions, err := s.Decisions(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]Agreement{}
	for effect := range effectSet(decisions) {
		a := AgreementOf(effect, decisions)
		out[string(effect)] = a
	}
	return out, nil
}

// Upsert 写一条建议。**同 (kind,target) 的旧 pending 先被取代。**
//
// 为什么先删旧 pending：模型每轮都会对同一个目标重新出建议，
// 不取代的话页面上会堆十条越来越旧的稿子，而"哪条是最新的"只能靠时间戳猜。
//
// 已 accepted/rejected 的历史**不动** —— 一致率就是拿它们算的（见迁移 0054 注释）。
func (s *Store) Upsert(ctx context.Context, kind Kind, payload Payload, rationale string, confidence *float64, inputs Payload) (string, error) {
	if err := ValidatePayload(kind, ActionOf(kind, payload), payload); err != nil {
		return "", err
	}
	target := Target(kind, payload)
	if strings.TrimSpace(target) == "" {
		// 没有 target 就没法去重，也没法表达"这条建议改的是什么东西"。
		return "", fmt.Errorf("%s 建议的 payload 里取不出 target（%s），无法落库", kind, targetHint(kind))
	}
	payloadJSON, err := MarshalPayload(payload)
	if err != nil {
		return "", err
	}
	if inputs == nil {
		inputs = Payload{}
	}
	inputsJSON, err := MarshalPayload(inputs)
	if err != nil {
		return "", err
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)

	// 取代旧 pending 与插入新建议必须**同事务**：分开两次写会在中途崩溃时
	// 留下"旧的删了、新的没进来"的窗口 —— 那个目标上一条建议都没有，
	// 而页面上完全看不出来（只是少了一条）。
	if _, err := tx.Exec(ctx, `
		DELETE FROM core_model_suggestions
		WHERE kind = $1 AND target = $2 AND status = 'pending'`, kind, target); err != nil {
		return "", err
	}
	var id string
	if err := tx.QueryRow(ctx, `
		INSERT INTO core_model_suggestions (kind, target, payload, rationale, confidence, inputs)
		VALUES ($1,$2,$3,$4,$5,$6)
		RETURNING id`, kind, target, payloadJSON, rationale, confidence, inputsJSON).Scan(&id); err != nil {
		return "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	return id, nil
}

// targetHint 缺 target 时告诉人该补哪个字段。
//
// 不写这句的话报错是"取不出 target"，而生成侧不知道该改哪个字段 ——
// 只能去读 Target() 的源码。
func targetHint(kind Kind) string {
	switch kind {
	case KindPlaybookDraft:
		return "需要 name"
	case KindRuleMapping:
		return "需要 pattern"
	case KindBranchCondition:
		return "需要 fault_class"
	case KindEdgeMining:
		return "需要 from 与 to"
	case KindVerdictAction, KindDisambiguation, KindCrossIncidentMerge:
		return "需要 ticket_id"
	case KindFalsePositive:
		return "需要 rule_name"
	}
	return "未知类型"
}

// Decide 采纳 / 驳回一条建议。
//
// accepted 时必须给 appliedRef（"这条建议最后改动了什么"）——
// 空着的话建议与目标表之间就没有任何可追溯的联系，
// 出了问题无法回答"这次改动是哪条建议带来的"。
//
// 返回影响行数：调用方要能区分「改了」与「这条 id 不存在 / 已经不是 pending」。
func (s *Store) Decide(ctx context.Context, id string, accepted bool, by, appliedRef string) (int64, error) {
	if strings.TrimSpace(id) == "" {
		return 0, fmt.Errorf("建议 id 不能为空")
	}
	st := StatusRejected
	if accepted {
		st = StatusAccepted
	}
	if accepted && strings.TrimSpace(appliedRef) == "" {
		return 0, fmt.Errorf("采纳建议必须记录它改动了什么（applied_ref 为空）")
	}
	// 只允许从 pending 转移：重复点采纳会覆盖 decided_at/by，
	// 让"谁在什么时候采纳的"变成最后一个点的人 —— 采纳审计就没了。
	tag, err := s.pool.Exec(ctx, `
		UPDATE core_model_suggestions
		SET status = $2, decided_by = $3, decided_at = now(), applied_ref = $4
		WHERE id = $1 AND status = 'pending'`, id, st, by, appliedRef)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// Get 读一条（采纳时要用它的 kind/payload 去执行落地）。
func (s *Store) Get(ctx context.Context, id string) (Suggestion, bool, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+suggestionCols+`
		FROM core_model_suggestions WHERE id = $1`, id)
	if err != nil {
		return Suggestion{}, false, err
	}
	defer rows.Close()
	if !rows.Next() {
		return Suggestion{}, false, rows.Err()
	}
	sg, err := scanSuggestion(rows)
	if err != nil {
		return Suggestion{}, false, err
	}
	list := []Suggestion{sg}
	if err := s.finish(ctx, list); err != nil {
		return Suggestion{}, false, err
	}
	return list[0], true, nil
}
