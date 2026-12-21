package ticket

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

var (
	ErrBadState  = errors.New("当前状态不允许这个操作")
	ErrForbidden = errors.New("无权操作")
)

type Event struct {
	Kind       string    `json:"kind"`
	ActorEmail string    `json:"actor_email"`
	ActorName  string    `json:"actor_name"`
	Body       string    `json:"body"`
	FromStatus string    `json:"from_status"`
	ToStatus   string    `json:"to_status"`
	At         time.Time `json:"at"`
}

// NewTicket 是建单的入参。
type NewTicket struct {
	Title       string
	Description string
	TeamName    string
	Severity    string
	CreatorMail string
	CreatorName string
}

// Create 建一张手工工单，并写入 create 事件。
func (s *Store) Create(ctx context.Context, in NewTicket) (*Ticket, error) {
	if in.Severity == "" {
		in.Severity = "S3"
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var id string
	err = tx.QueryRow(ctx, `
		INSERT INTO core_tickets (id, code, title, description, status, severity, source,
			team_name, creator_email, creator_name)
		VALUES (gen_random_uuid(),
		        'INC-' || to_char(now(), 'YYYYMMDD') || '-' || lpad(nextval('core_ticket_code_seq')::text, 3, '0'),
		        $1, $2, 'open', $3, 'manual', $4, $5, $6)
		RETURNING id::text`,
		in.Title, in.Description, in.Severity, in.TeamName, in.CreatorMail, in.CreatorName).Scan(&id)
	if err != nil {
		return nil, err
	}
	if err := addEvent(ctx, tx, id, "create", in.CreatorMail, in.CreatorName, "", "", "open"); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

// transition 是状态变更的公共骨架：带条件更新，防止并发下重复流转。
func (s *Store) transition(ctx context.Context, id, kind, actor, name, body string,
	from []string, to string, extraSet string, extraArgs ...any) (*Ticket, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var cur string
	err = tx.QueryRow(ctx, `SELECT status FROM core_tickets WHERE id = $1 FOR UPDATE`, id).Scan(&cur)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	ok := false
	for _, f := range from {
		if cur == f {
			ok = true
			break
		}
	}
	if !ok {
		return nil, fmt.Errorf("%w（当前 %s）", ErrBadState, cur)
	}

	q := `UPDATE core_tickets SET status = $2, updated_at = now()` + extraSet + ` WHERE id = $1`
	args := append([]any{id, to}, extraArgs...)
	if _, err := tx.Exec(ctx, q, args...); err != nil {
		return nil, err
	}
	if err := addEvent(ctx, tx, id, kind, actor, name, body, cur, to); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

// Claim 认领：open → in_progress，并把自己设为处理人。
func (s *Store) Claim(ctx context.Context, id, email, name string) (*Ticket, error) {
	return s.transition(ctx, id, "claim", email, name, "",
		[]string{"open"}, "in_progress",
		`, assignee_email = $3, assignee_name = $4, acknowledged_at = now()`, email, name)
}

// Assign 指派给某人。
//
// 指派 ≠ 接手：状态不变，acknowledged_at 清空 —— 被指派的人还要点「确认接手」。
// 这样「谁该处理」和「谁在处理」是两件事，跟 portal 一致。
func (s *Store) Assign(ctx context.Context, id, actorEmail, actorName, assigneeEmail, assigneeName string) (*Ticket, error) {
	if strings.TrimSpace(assigneeEmail) == "" {
		return nil, errors.New("被指派人不能为空")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var status, prevEmail string
	err = tx.QueryRow(ctx, `SELECT status, coalesce(assignee_email,'') FROM core_tickets WHERE id = $1 FOR UPDATE`, id).
		Scan(&status, &prevEmail)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if status == "closed" {
		return nil, fmt.Errorf("%w（已关闭的工单不能再指派）", ErrBadState)
	}

	if _, err := tx.Exec(ctx, `
		UPDATE core_tickets
		SET assignee_email = $2, assignee_name = $3, assigned_at = now(),
		    acknowledged_at = NULL, updated_at = now()
		WHERE id = $1`, id, assigneeEmail, assigneeName); err != nil {
		return nil, err
	}

	kind := "assign"
	body := fmt.Sprintf("指派给 %s", displayName(assigneeEmail, assigneeName))
	if prevEmail != "" && prevEmail != assigneeEmail {
		kind = "transfer"
		body = fmt.Sprintf("从 %s 转派给 %s", prevEmail, displayName(assigneeEmail, assigneeName))
	}
	if err := addEvent(ctx, tx, id, kind, actorEmail, actorName, body, status, status); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

// Acknowledge 被指派人确认接手：open → in_progress。
//
// force=true 时跳过「必须是本人」的检查（管理员代确认用）。代确认不改被指派人 ——
// 单子还是他的，只是确认「已经有人在处理了」这件事。
func (s *Store) Acknowledge(ctx context.Context, id, email, name string, force bool) (*Ticket, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var status, assignee string
	err = tx.QueryRow(ctx, `SELECT status, coalesce(assignee_email,'') FROM core_tickets WHERE id = $1 FOR UPDATE`, id).
		Scan(&status, &assignee)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if status != "open" {
		return nil, fmt.Errorf("%w（当前 %s，只有待处理的工单需要确认接手）", ErrBadState, status)
	}
	if !force && assignee != "" && assignee != email {
		return nil, fmt.Errorf("%w（这张单指派给了 %s，需要对方确认或由管理员转派）", ErrBadState, assignee)
	}

	if _, err := tx.Exec(ctx, `
		UPDATE core_tickets
		SET status = 'in_progress', acknowledged_at = now(), updated_at = now(),
		    assignee_email = coalesce(nullif(assignee_email,''), $2),
		    assignee_name  = coalesce(nullif(assignee_name,''),  $3)
		WHERE id = $1`, id, email, name); err != nil {
		return nil, err
	}
	if err := addEvent(ctx, tx, id, "acknowledge", email, name, "已确认接手", "open", "in_progress"); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

// AckGroupResult 是整组确认接手的结果（ADR 0002 Q6）。
type AckGroupResult struct {
	// Acked 是本次确认接手的单数（open → in_progress）。
	Acked int `json:"acked"`
	// Skipped 是已指派给别人、且调用方不是管理员而没有动的单数。
	// 返回而不是报错：整组接手是一键动作，不能因为其中一张指派给了别人就
	// 整组失败（那一张本来就不该由我确认）。
	Skipped int `json:"skipped"`
}

// AcknowledgeIncident 一次确认接手整个实例（ADR 0002 Q6）。
//
// 与逐张 Acknowledge 的差别只在入口：事务内把该实例下所有 status='open'
// 的工单置为 in_progress、写 acknowledged_at、补填空白的指派人，并逐单写
// acknowledge 时间线。升序按 id 锁（FOR UPDATE）避免与逐张确认死锁。
//
// 指派给别人的单且 force=false 时跳过（与 Acknowledge 同一条规则）：
// 不能因为别人名下的单也顺手把它认成我接的。
func (s *Store) AcknowledgeIncident(ctx context.Context, incidentID, email, name string, force bool) (AckGroupResult, error) {
	var res AckGroupResult
	if strings.TrimSpace(incidentID) == "" {
		return res, ErrNotFound
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return res, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rows, err := tx.Query(ctx, `
		SELECT id::text, coalesce(assignee_email,'')
		FROM core_tickets
		WHERE incident_id = $1::uuid AND status = 'open'
		ORDER BY id
		FOR UPDATE`, incidentID)
	if err != nil {
		return res, err
	}
	type row struct{ id, assignee string }
	var todo []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.assignee); err != nil {
			rows.Close()
			return res, err
		}
		todo = append(todo, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return res, err
	}
	for _, r := range todo {
		if !force && r.assignee != "" && r.assignee != email {
			res.Skipped++
			continue
		}
		if _, err := tx.Exec(ctx, `
			UPDATE core_tickets
			SET status = 'in_progress', acknowledged_at = now(), updated_at = now(),
			    assignee_email = coalesce(nullif(assignee_email,''), $2),
			    assignee_name  = coalesce(nullif(assignee_name,''),  $3)
			WHERE id = $1`, r.id, email, name); err != nil {
			return res, err
		}
		if err := addEvent(ctx, tx, r.id, "acknowledge", email, name,
			"已确认接手（整组确认）", "open", "in_progress"); err != nil {
			return res, err
		}
		res.Acked++
	}
	if err := tx.Commit(ctx); err != nil {
		return res, err
	}
	return res, nil
}

// Reopen 重开：resolved/closed → open，计数 +1。
func (s *Store) Reopen(ctx context.Context, id, email, name, reason string) (*Ticket, error) {
	if len([]rune(strings.TrimSpace(reason))) < 4 {
		return nil, errors.New("重开原因至少写 4 个字")
	}
	// 清 flapping：人工重开意味着这已按真故障处理，"抖动中"的标签必须摘掉，
	// 否则页面会自相矛盾（flap_count 保留，抖动历史仍可查）。
	return s.transition(ctx, id, "reopen", email, name, reason,
		[]string{"resolved", "closed"}, "open",
		`, reopen_count = reopen_count + 1, resolved_at = NULL, closed_at = NULL,
		   acknowledged_at = NULL, root_cause = '', resolution = '', flapping = false`)
}

// displayName 优先用显示名，没有就用邮箱。
func displayName(email, name string) string {
	if strings.TrimSpace(name) != "" {
		return name
	}
	return email
}

// Resolve 解决：open/in_progress → resolved，记处理过程。
func (s *Store) Resolve(ctx context.Context, id, email, name, rootCause, resolution string) (*Ticket, error) {
	if len([]rune(strings.TrimSpace(rootCause))) < 4 {
		return nil, errors.New("根因分析至少写 4 个字")
	}
	if len([]rune(strings.TrimSpace(resolution))) < 4 {
		return nil, errors.New("处理过程至少写 4 个字")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var cur string
	if err := tx.QueryRow(ctx, `SELECT status FROM core_tickets WHERE id = $1 FOR UPDATE`, id).Scan(&cur); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if cur != "open" && cur != "in_progress" {
		return nil, fmt.Errorf("%w（当前 %s）", ErrBadState, cur)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE core_tickets
		SET status='resolved', root_cause=$2, resolution=$3, resolved_at=now(), updated_at=now()
		WHERE id=$1`, id, strings.TrimSpace(rootCause), strings.TrimSpace(resolution)); err != nil {
		return nil, err
	}
	// 事件里两段都记：根因说明"为什么"，处理过程说明"做了什么"
	body := fmt.Sprintf("根因：%s\n处理：%s", strings.TrimSpace(rootCause), strings.TrimSpace(resolution))
	if err := addEvent(ctx, tx, id, "resolve", email, name, body, cur, "resolved"); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

// Close 关闭：resolved 才允许关；open/in_progress 直接关也接受，但记一笔。
// Close 关闭：resolved → closed。复盘可写可不写（不是每张单都值得复盘）。
func (s *Store) Close(ctx context.Context, id, email, name, review string) (*Ticket, error) {
	return s.transition(ctx, id, "close", email, name, review,
		[]string{"open", "in_progress", "resolved"}, "closed",
		`, closed_at = now(), review = coalesce(nullif($3,''), review)`, strings.TrimSpace(review))
}

// Comment 加一条评论，不改状态。
func (s *Store) Comment(ctx context.Context, id, email, name, body string) error {
	if len([]rune(body)) < 1 {
		return errors.New("评论不能为空")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var cur string
	if err := tx.QueryRow(ctx, `SELECT status FROM core_tickets WHERE id = $1`, id).Scan(&cur); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	if err := addEvent(ctx, tx, id, "comment", email, name, body, cur, cur); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// claimRequestBlocked 判断某个状态下的单还能不能「申请接手」（US-302）。
//
// 返回非空字符串表示**该拒绝**，内容是给用户看的理由。
// 抽成纯函数是为了让它能被测试钉住 —— 这条判据有一个必须明确的取舍：
//   - closed：已收口，申请接手没有任何后续动作能跟上，申请了也没人处理。
//     必须**明确报错**而不是静默丢弃（静默丢弃会让研发以为申请成功了）。
//   - resolved：**仍可申请**。研发对整个故障实例可能还有话说，而实例本身
//     还在（其他单还没好）。把它一并挡掉是过度收窄。
func claimRequestBlocked(status string) string {
	if status == "closed" {
		return "已关闭的工单不能申请接手"
	}
	return ""
}

// ClaimRequest 订阅者「申请接手」：**只记一条事件**，状态与 ack 都不动（US-302）。
//
// 为什么不复用 Claim：Claim 是 open → in_progress 并写 acknowledged_at，
// 而 acknowledged_at 正是升级判据的输入（未确认才升级）。订阅者（研发）
// 点一下申请就把这单变成处理中、同时停掉升级倒计时 —— 运维还没看，
// 升级就已经不可能发生了。那不是"申请接手"，是"悄悄接管"。
//
// 与 Comment 同形（同一套"取当前状态 → 写事件 → 提交"），差别只在 kind：
// from/to 都写当前状态，所以时间线上看得出"这行没改状态"。
func (s *Store) ClaimRequest(ctx context.Context, id, email, name, body string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var cur string
	if err := tx.QueryRow(ctx, `SELECT status FROM core_tickets WHERE id = $1`, id).Scan(&cur); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	if reason := claimRequestBlocked(cur); reason != "" {
		return fmt.Errorf("%w（%s）", ErrBadState, reason)
	}
	// from == to == cur：这条事件**刻意不表达状态变化**。
	// 一旦有人把它改成 transition，升级倒计时就会被申请动作停掉。
	if err := addEvent(ctx, tx, id, "claim_request", email, name, strings.TrimSpace(body), cur, cur); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Events 返回一张工单的活动流，按时间正序（详情页从上往下读）。
func (s *Store) Events(ctx context.Context, id string) ([]Event, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT kind, actor_email, actor_name, body, from_status, to_status, at
		FROM core_ticket_events WHERE ticket_id = $1 ORDER BY at`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]Event, 0, 8)
	for rows.Next() {
		var e Event
		if err := rows.Scan(&e.Kind, &e.ActorEmail, &e.ActorName, &e.Body, &e.FromStatus, &e.ToStatus, &e.At); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func addEvent(ctx context.Context, tx pgx.Tx, ticketID, kind, email, name, body, from, to string) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO core_ticket_events (ticket_id, kind, actor_email, actor_name, body, from_status, to_status)
		VALUES ($1,$2,$3,$4,$5,$6,$7)`, ticketID, kind, email, name, body, from, to)
	return err
}
