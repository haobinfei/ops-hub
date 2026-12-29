// Package audit 是 core 的审计流水：只追加，不修改。
//
// 与 authd 的分工：authd 记登录/token 事件，core 记业务动作（批了哪张单、
// 改了谁的权限）。两边都写同一个库的不同表，合并查询由界面负责。
package audit

import (
	"context"
	"encoding/json"

	"github.com/jackc/pgx/v5/pgxpool"
)

type Event struct {
	At       string         `json:"at"`
	Actor    string         `json:"actor"`
	Action   string         `json:"action"`
	Object   string         `json:"object"`
	ObjectID string         `json:"object_id"`
	Detail   map[string]any `json:"detail"`
}

type Recorder struct{ pool *pgxpool.Pool }

func New(pool *pgxpool.Pool) *Recorder { return &Recorder{pool: pool} }

// Record 写一条审计。失败只返回错误，不 panic —— 调用方决定是否因此拒绝请求。
func (r *Recorder) Record(ctx context.Context, actor, actorID, action, object, objectID string, detail map[string]any) error {
	if r == nil || r.pool == nil {
		// 测试里 Server 用 nil 连接池构造；没有库就不写审计，不让业务路径因审计不可用而失败。
		return nil
	}
	if detail == nil {
		detail = map[string]any{}
	}
	b, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	_, err = r.pool.Exec(ctx, `
		INSERT INTO core_audit (actor, actor_id, action, object, object_id, detail)
		VALUES ($1, nullif($2,'')::uuid, $3, $4, $5, $6)`, actor, actorID, action, object, objectID, b)
	return err
}

func (r *Recorder) List(ctx context.Context, limit int) ([]Event, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := r.pool.Query(ctx, `
		SELECT to_char(at, 'YYYY-MM-DD HH24:MI'), actor, action, object, object_id, detail
		FROM core_audit ORDER BY at DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]Event, 0, limit)
	for rows.Next() {
		var e Event
		var raw []byte
		if err := rows.Scan(&e.At, &e.Actor, &e.Action, &e.Object, &e.ObjectID, &raw); err != nil {
			return nil, err
		}
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &e.Detail)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
